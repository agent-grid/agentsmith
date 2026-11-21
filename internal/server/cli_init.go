package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// tailscaleFallbacks are tried, in order, after `tailscale` on PATH:
// Homebrew on Apple silicon and Intel, then the macOS app bundle's CLI.
var tailscaleFallbacks = []string{
	"/opt/homebrew/bin/tailscale",
	"/usr/local/bin/tailscale",
	"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
}

// tailscaleIPv4 asks `tailscale ip -4` for this machine's address. Only
// `server init --tailscale` calls it; `server run` never does.
func tailscaleIPv4() (string, error) {
	var bins []string
	if p, err := exec.LookPath("tailscale"); err == nil {
		bins = append(bins, p)
	}
	for _, p := range tailscaleFallbacks {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			bins = append(bins, p)
		}
	}
	if len(bins) == 0 {
		return "", errors.New("tailscale CLI not found on PATH, in /opt/homebrew/bin, /usr/local/bin or the Tailscale app; install Tailscale or use --listen")
	}
	for _, bin := range bins {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		out, err := exec.CommandContext(ctx, bin, "ip", "-4").Output()
		cancel()
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(bytes.NewReader(out))
		for sc.Scan() {
			if ip := net.ParseIP(string(bytes.TrimSpace(sc.Bytes()))); ip != nil && ip.To4() != nil {
				return ip.String(), nil
			}
		}
	}
	return "", errors.New("`tailscale ip -4` returned no IPv4 address; is Tailscale connected?")
}

type initOptions struct {
	Tailscale    bool
	Listen       string
	PublicURL    string
	InsecureHTTP bool
	TLSCert      string
	TLSKey       string
	DataDir      string
	Force        bool
	AppClientID  string
	AppSlug      string
}

// initServer writes server.json, creates the database and sets a fresh
// admin password, which it returns.
func (c *cli) initServer(o initOptions) (Config, string, error) {
	var cfg Config
	if o.Tailscale && o.Listen != "" {
		return cfg, "", errors.New("use either --tailscale or --listen, not both")
	}
	dir, err := resolveDataDir(o.DataDir)
	if err != nil {
		return cfg, "", err
	}
	cfg.DataDir = dir
	cfg.Listen = o.Listen
	if o.Tailscale {
		ip, err := c.tailscaleIP()
		if err != nil {
			return cfg, "", err
		}
		cfg.Listen = net.JoinHostPort(ip, strconv.Itoa(defaultPort))
		cfg.PlainHTTPOK = true // Tailscale encrypts the transport
	}
	if cfg.Listen == "" {
		cfg.Listen = defaultListen
	}
	if err := validListen(cfg.Listen); err != nil {
		return cfg, "", err
	}
	if (o.TLSCert == "") != (o.TLSKey == "") {
		return cfg, "", errors.New("--tls-cert and --tls-key go together")
	}
	for _, f := range []string{o.TLSCert, o.TLSKey} {
		if f == "" {
			continue
		}
		abs, err := filepath.Abs(f)
		if err != nil {
			return cfg, "", err
		}
		if _, err := os.Stat(abs); err != nil {
			return cfg, "", fmt.Errorf("TLS file: %w", err)
		}
	}
	cfg.TLSCert, cfg.TLSKey = absOrEmpty(o.TLSCert), absOrEmpty(o.TLSKey)
	pub := o.PublicURL
	if pub == "" {
		host, _, _ := net.SplitHostPort(cfg.Listen)
		if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
			return cfg, "", errors.New("--public-url is required when listening on all interfaces")
		}
		pub = "http://" + cfg.Listen
		if cfg.TLSCert != "" {
			pub = "https://" + cfg.Listen
		}
	}
	if cfg.PublicURL, err = normalizePublicURL(pub); err != nil {
		return cfg, "", err
	}
	if cfg.TLSCert != "" && strings.HasPrefix(cfg.PublicURL, "http://") {
		return cfg, "", fmt.Errorf("with --tls-cert the public URL must be https, not %s", cfg.PublicURL)
	}
	if o.InsecureHTTP {
		cfg.PlainHTTPOK = true
	}
	if err := validateGitHubApp(o.AppClientID, o.AppSlug); err != nil {
		return cfg, "", err
	}
	cfg.GitHubAppClientID, cfg.GitHubAppSlug = o.AppClientID, o.AppSlug
	if cfg.transportRefused() {
		return cfg, "", fmt.Errorf("refusing: %s. "+
			"Plain HTTP is only safe over an encrypted overlay (Tailscale, WireGuard); if that is the case, say so with --insecure-http. "+
			"Otherwise give --tls-cert/--tls-key and an https --public-url", cfg.transportProblem())
	}
	if _, err := os.Stat(configPath(dir)); err == nil && !o.Force {
		return cfg, "", fmt.Errorf("%s already exists; pass --force to overwrite it (this also resets the admin password)", configPath(dir))
	}
	if err := ensurePrivateDir(dir); err != nil {
		return cfg, "", err
	}
	if err := securePaths(dir); err != nil {
		return cfg, "", err
	}
	// server.json first (atomic temp + rename). If it cannot be written, the
	// old password and sessions are untouched.
	if err := c.writeConfig(cfg); err != nil {
		return cfg, "", fmt.Errorf("writing %s: %w (the admin password was not changed)", configPath(dir), err)
	}
	// Then the password and the session purge, in one transaction.
	notChanged := func(err error) error {
		return fmt.Errorf("%s was written, but setting the admin password failed: %w. "+
			"Any previous admin password still works; re-run `agentsmith server init --force` or `agentsmith server passwd`", configPath(dir), err)
	}
	st, err := openStore(dir)
	if err != nil {
		return cfg, "", notChanged(err)
	}
	defer st.Close()
	pw, err := generatePassword()
	if err != nil {
		return cfg, "", notChanged(err)
	}
	if err := setAdminPassword(context.Background(), st, pw); err != nil {
		return cfg, "", notChanged(err)
	}
	return cfg, pw, nil
}

// setAdminPassword stores the bcrypt hash and logs every session out, in one
// transaction (store.SetAdminPasswordHash).
func setAdminPassword(ctx context.Context, st interface {
	SetAdminPasswordHash(context.Context, string) error
}, pw string) error {
	h, err := hashPassword(pw)
	if err != nil {
		return err
	}
	return st.SetAdminPasswordHash(ctx, h)
}

func absOrEmpty(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

func (c *cli) init(args []string) error {
	fs := c.flagSet("init")
	var o initOptions
	fs.BoolVar(&o.Tailscale, "tailscale", false, "bind only this machine's Tailscale IPv4 address, port 7878")
	fs.StringVar(&o.Listen, "listen", "", "listen address host:port (default "+defaultListen+")")
	fs.StringVar(&o.PublicURL, "public-url", "", "URL browsers and agents use (default http://<listen>)")
	fs.BoolVar(&o.InsecureHTTP, "insecure-http", false, "allow plain HTTP across the network (encrypted overlay only)")
	fs.StringVar(&o.TLSCert, "tls-cert", "", "TLS certificate file (PEM), stored in server.json")
	fs.StringVar(&o.TLSKey, "tls-key", "", "TLS key file (PEM), stored in server.json")
	fs.StringVar(&o.DataDir, "data-dir", "", "data directory (default ~/.agentsmith/server, /var/lib/agentsmith as root)")
	fs.StringVar(&o.AppClientID, "github-app-client-id", "", "your own GitHub App's client ID (with --github-app-slug; default: the built-in app)")
	fs.StringVar(&o.AppSlug, "github-app-slug", "", "your own GitHub App's slug, as in github.com/apps/<slug>")
	fs.BoolVar(&o.Force, "force", false, "overwrite an existing server.json and reset the admin password")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	cfg, pw, err := c.initServer(o)
	if err != nil {
		return err
	}
	if p := cfg.transportProblem(); p != "" {
		fmt.Fprintf(c.stderr, "warning: %s; use plain HTTP only over an encrypted overlay such as Tailscale or WireGuard\n", p)
	}
	fmt.Fprintf(c.stdout, "Agent Smith server initialised in %s\n\n", cfg.DataDir)
	fmt.Fprintf(c.stdout, "  URL:       %s\n", cfg.PublicURL)
	fmt.Fprintf(c.stdout, "  Listen:    %s\n", cfg.Listen)
	fmt.Fprintf(c.stdout, "  Password:  %s\n\n", pw)
	fmt.Fprintf(c.stdout, "The admin password is shown only once. Reset it with: agentsmith server passwd\n")
	fmt.Fprintf(c.stdout, "Start the server with: agentsmith server run --data-dir %s\n", cfg.DataDir)
	return nil
}
