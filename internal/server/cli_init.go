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

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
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
	// Password is the admin password to set; empty means generate one.
	Password string
	// PasswordFile, when set, receives the password in a new 0600 file
	// before anything else is written.
	PasswordFile string
}

// initServer writes server.json, creates the database and sets a fresh
// admin password, which it returns.
func (c *cli) initServer(o initOptions) (Config, string, error) {
	var cfg Config
	if o.Tailscale && o.Listen != "" {
		return cfg, "", cliutil.Usagef("use either --tailscale or --listen, not both")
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
		return cfg, "", cliutil.Usagef("--tls-cert and --tls-key go together")
	}
	for _, f := range []struct{ flag, path string }{{"--tls-cert", o.TLSCert}, {"--tls-key", o.TLSKey}} {
		if f.path == "" {
			continue
		}
		// Named by option, never by path: a secret may sit in its place.
		if _, err := os.Stat(f.path); err != nil {
			return cfg, "", cliutil.Usagef("%s: cannot read the file; give the path of the PEM file", f.flag)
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
		return cfg, "", cliutil.Wrap(cliutil.Usage, err)
	}
	if cfg.TLSCert != "" && strings.HasPrefix(cfg.PublicURL, "http://") {
		return cfg, "", fmt.Errorf("with --tls-cert the public URL must be https, not %s", cfg.PublicURL)
	}
	if o.InsecureHTTP {
		cfg.PlainHTTPOK = true
	}
	if err := validateGitHubApp(o.AppClientID, o.AppSlug); err != nil {
		// Named by option, never by value (SPEC §8: errors repeat no flag values).
		return cfg, "", cliutil.Usagef("--github-app-client-id and --github-app-slug go together; the client ID is letters, digits, '.', '_' or '-', the slug lower-case letters, digits and '-'")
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
	// Validate an existing data dir before creating anything, so a failed
	// init never cleans up in a directory that was not ours to begin with.
	dirExisted := pathExists(dir)
	if dirExisted {
		if err := securePaths(dir); err != nil {
			return cfg, "", err
		}
	}
	// A -wal or -shm without its database may hold committed data; SQLite
	// would replay it into a new database. Leave it for the admin.
	db := filepath.Join(dir, dbFileName)
	dbExisted := pathExists(db)
	if !dbExisted && pathExists(db+".handsoff") {
		return cfg, "", errors.New("inventory checkpoint without its database, verify the restore before initializing")
	}
	if !dbExisted && (pathExists(db+"-wal") || pathExists(db+"-shm")) {
		return cfg, "", fmt.Errorf("%s-wal or -shm exists without %s and may hold data; move them out of %s, then run init again", dbFileName, dbFileName, dir)
	}
	pw := o.Password
	if pw == "" {
		if pw, err = generatePassword(); err != nil {
			return cfg, "", err
		}
	}
	// created lists what this invocation created, each path recorded right
	// after it was created. A failure removes exactly those, newest first;
	// anything that existed before (a WAL, an old server.json) is kept.
	var created []string
	var st interface{ Close() error }
	rollback := func(err error) error {
		if st != nil {
			_ = st.Close()
			st = nil
		}
		for i := len(created) - 1; i >= 0; i-- {
			_ = os.Remove(created[i])
		}
		return err
	}
	// The password file comes first, created exclusively: if that fails,
	// nothing else has been written and a corrected retry just works.
	if o.PasswordFile != "" {
		final, err := passwordFileOutside(o.PasswordFile, dir)
		if err != nil {
			return cfg, "", err
		}
		if err := cliutil.WriteSecretFile(final, pw); err != nil {
			return cfg, "", fmt.Errorf("%w; nothing was initialised", err)
		}
		created = append(created, final)
	}
	if !dirExisted {
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return cfg, "", rollback(err)
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return cfg, "", rollback(err)
		}
		created = append(created, dir)
		if err := securePaths(dir); err != nil {
			return cfg, "", rollback(err)
		}
	}
	// server.json first (atomic temp + rename). If it cannot be written, the
	// old password and sessions are untouched.
	cfgExisted := pathExists(configPath(dir))
	if err := c.writeConfig(cfg); err != nil {
		return cfg, "", rollback(fmt.Errorf("writing %s: %w (the admin password was not changed)", configPath(dir), err))
	}
	if !cfgExisted {
		created = append(created, configPath(dir))
	}
	// Then the password and the session purge, in one transaction.
	notChanged := func(err error) error {
		if !cfgExisted {
			return rollback(fmt.Errorf("setting the admin password failed: %w; what init created was removed, fix the cause and run init again", err))
		}
		return rollback(fmt.Errorf("%s was written, but setting the admin password failed: %w. "+
			"Any previous admin password still works; re-run `agentsmith server init --force` or `agentsmith server passwd`", configPath(dir), err))
	}
	opened, err := openStore(dir)
	if !dbExisted && pathExists(db) {
		// A new database and the sidecars SQLite makes for it are ours (none
		// existed before, checked above), even when opening it then failed.
		created = append(created, db, db+"-wal", db+"-shm")
	}
	if err != nil {
		return cfg, "", notChanged(err)
	}
	st = opened
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()
	if err := setAdminPassword(context.Background(), opened, pw); err != nil {
		return cfg, "", notChanged(err)
	}
	return cfg, pw, nil
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// passwordFileOutside resolves a --password-file path the way the kernel
// will: the parent directory with its symlinks and ".." resolved
// (EvalSymlinks, before any cleaning), plus a plain final name. It refuses
// a parent inside the data dir, comparing each ancestor with os.SameFile so
// a case variant on a case-insensitive filesystem cannot slip past. The
// caller opens exactly the returned path.
func passwordFileOutside(file, dataDir string) (string, error) {
	parent, base := ".", file
	if i := strings.LastIndex(file, "/"); i >= 0 {
		parent, base = file[:i], file[i+1:]
		if parent == "" {
			parent = "/"
		}
	}
	if base == "" || base == "." || base == ".." {
		return "", cliutil.Usagef("the password file path must end in a file name")
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", cliutil.Usagef("the password file's directory does not exist or cannot be read")
	}
	if resolved, err = filepath.Abs(resolved); err != nil {
		return "", err
	}
	if dfi, err := os.Stat(dataDir); err == nil {
		for a := resolved; ; a = filepath.Dir(a) {
			if afi, err := os.Stat(a); err == nil && os.SameFile(afi, dfi) {
				return "", cliutil.Usagef("the password file must be outside the data dir; give a path elsewhere")
			}
			if filepath.Dir(a) == a {
				break
			}
		}
	}
	return filepath.Join(resolved, base), nil
}

// setAdminPassword stores the bcrypt hash, logs every session out and
// revokes every API token, in one transaction (store.SetAdminPasswordHash).
func setAdminPassword(ctx context.Context, st adminPasswordStore, pw string) error {
	_, err := resetAdminPassword(ctx, st, pw)
	return err
}

type adminPasswordStore interface {
	SetAdminPasswordHash(context.Context, string) (int, error)
}

// resetAdminPassword is setAdminPassword returning how many API tokens the
// reset revoked.
func resetAdminPassword(ctx context.Context, st adminPasswordStore, pw string) (int, error) {
	h, err := hashPassword(pw)
	if err != nil {
		return 0, err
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
	pwStdin := fs.Bool("password-stdin", false, "read the admin password (8-72 bytes) from stdin instead of generating one")
	pwFile := fs.String("password-file", "", "write the generated admin password to this file (mode 0600) instead of printing it")
	asJSON := fs.Bool("json", false, "print one JSON object")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		// Never echo it: after the boolean --password-stdin it may be a password.
		return cliutil.Usagef("unexpected argument; run `agentsmith server init -h` (the password goes on stdin with --password-stdin)")
	}
	if *pwFile != "" {
		if err := cliutil.CheckNewSecretPath(*pwFile); err != nil {
			return err
		}
	}
	pw, err := c.passwordInput(*pwStdin, *pwFile)
	if err != nil {
		return err
	}
	o.Password, o.PasswordFile = pw, *pwFile
	cfg, pw, err := c.initServer(o)
	if err != nil {
		return err
	}
	if p := cfg.transportProblem(); p != "" {
		fmt.Fprintf(c.stderr, "warning: %s; use plain HTTP only over an encrypted overlay such as Tailscale or WireGuard\n", p)
	}
	shown := !*pwStdin && *pwFile == ""
	if *asJSON {
		res := api.ServerInitResult{DataDir: cfg.DataDir, PublicURL: cfg.PublicURL, Listen: cfg.Listen}
		if *pwFile != "" {
			res.PasswordFile = absOrEmpty(*pwFile)
		}
		if shown {
			res.Password = pw
		}
		return cliutil.WriteJSON(c.stdout, res)
	}
	fmt.Fprintf(c.stdout, "AgentSmith server initialised in %s\n\n", cfg.DataDir)
	fmt.Fprintf(c.stdout, "  URL:       %s\n", cfg.PublicURL)
	fmt.Fprintf(c.stdout, "  Listen:    %s\n", cfg.Listen)
	switch {
	case shown:
		fmt.Fprintf(c.stdout, "  Password:  %s\n\n", pw)
		fmt.Fprintf(c.stdout, "The admin password is shown only once. Reset it with: agentsmith server passwd\n")
	case *pwFile != "":
		fmt.Fprintf(c.stdout, "  Password:  written to %s (mode 0600)\n\n", absOrEmpty(*pwFile))
	default:
		fmt.Fprintf(c.stdout, "  Password:  the one given on stdin\n\n")
	}
	fmt.Fprintf(c.stdout, "Start the server with: agentsmith server run --data-dir %s\n", cfg.DataDir)
	return nil
}

// passwordInput reads --password-stdin. It refuses a terminal (the password
// would echo) and combining it with --password-file. An empty result means
// "generate one".
func (c *cli) passwordInput(fromStdin bool, file string) (string, error) {
	if !fromStdin {
		return "", nil
	}
	if file != "" {
		return "", cliutil.Usagef("use either --password-stdin or --password-file, not both")
	}
	if c.stdinTTY() {
		return "", cliutil.Usagef("--password-stdin refuses a terminal (the password would echo); pipe it in, e.g. `agentsmith server init --password-stdin < pwfile`")
	}
	pw, err := c.readSecretStdin(1024)
	if err != nil {
		return "", err
	}
	if len(pw) < 8 || len(pw) > 72 {
		return "", cliutil.Usagef("the password on stdin must be 8-72 bytes")
	}
	return pw, nil
}
