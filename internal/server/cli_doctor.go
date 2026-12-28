package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

// doctor handles `agentsmith server doctor`. It only reads: it never
// tightens modes (unlike other server commands), reads the database from a
// private copy (store.OpenSnapshot) so no -wal or -shm appears in the data
// dir, and its one request is GET /healthz.
func (c *cli) doctor(args []string) error {
	fs := c.flagSet("doctor")
	dataDir := fs.String("data-dir", "", "data directory (default ~/.agentsmith/server, /var/lib/agentsmith as root)")
	asJSON := fs.Bool("json", false, "print one JSON object")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return cliutil.Usagef("unexpected argument; run `agentsmith server doctor -h`")
	}
	dir, err := resolveDataDir(*dataDir)
	if err != nil {
		return err
	}
	if err := refuseForeignRoot(dir, "server doctor"); err != nil {
		return err
	}
	report := serverDoctor(context.Background(), dir, c.healthCheck)
	if *asJSON {
		if err := cliutil.WriteJSON(c.stdout, report); err != nil {
			return err
		}
	} else {
		printDoctor(c, report)
	}
	failed := 0
	for _, ch := range report.Checks {
		if ch.Status == api.CheckFail {
			failed++
		}
	}
	if failed > 0 {
		return cliutil.MarkReported(cliutil.Errorf(cliutil.CheckFailed, "server doctor: %d check(s) failed; apply the fix lines, then run it again", failed))
	}
	return nil
}

func printDoctor(c *cli, report api.DoctorReport) {
	table := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	for _, ch := range report.Checks {
		fmt.Fprintf(table, "%s\t%s\t%s\n", ch.Status, ch.Name, ch.Message)
		if ch.Fix != "" {
			fmt.Fprintf(table, "\t\tfix: %s\n", ch.Fix)
		}
	}
	_ = table.Flush()
}

// healthInfo is what a healthy /healthz answer says about the server.
type healthInfo struct {
	Dev bool // the server runs with --dev
}

// healthCheck GETs <public_url>/healthz; replaceable in tests.
func (c *cli) healthCheck(ctx context.Context, publicURL string) (healthInfo, error) {
	if c.health != nil {
		return c.health(ctx, publicURL)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, publicURL+"/healthz", nil)
	if err != nil {
		return healthInfo{}, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		var unknown x509.UnknownAuthorityError
		if errors.As(err, &unknown) {
			return healthInfo{}, errors.New("TLS certificate is not trusted by this machine")
		}
		return healthInfo{}, errors.New("no answer")
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return healthInfo{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return healthInfo{Dev: resp.Header.Get(devUIHeader) != ""}, nil
}

type serverChecks []api.DoctorCheck

func (s *serverChecks) add(name, status, message, fix string) {
	if status == api.CheckOK {
		fix = ""
	}
	*s = append(*s, api.DoctorCheck{Name: name, Status: status, Message: message, Fix: fix})
}

func serverDoctor(ctx context.Context, dir string, health func(context.Context, string) (healthInfo, error)) api.DoctorReport {
	var out serverChecks
	initFix := "run `agentsmith server init --data-dir " + cliutil.ShellQuote(dir) + "` (see `agentsmith server init -h`)"
	if !checkDataDir(&out, dir, initFix) {
		return finish(out)
	}
	cfg, err := loadConfig(dir)
	if err != nil {
		out.add("server.config", api.CheckFail, cliutil.Line(err), initFix)
		return finish(out)
	}
	out.add("server.config", api.CheckOK, fmt.Sprintf("%s: listen %s, public URL %s", configPath(dir), cfg.Listen, cfg.PublicURL), "")
	checkTransport(&out, cfg)
	info, err := health(ctx, cfg.PublicURL)
	if err != nil {
		out.add("server.health", api.CheckFail, fmt.Sprintf("%s/healthz: %v", cfg.PublicURL, err),
			"start the server: `agentsmith server run --data-dir "+cliutil.ShellQuote(dir)+"`, or `sudo agentsmith service install server --user USER --data-dir "+cliutil.ShellQuote(dir)+"`")
	} else {
		out.add("server.health", api.CheckOK, cfg.PublicURL+" answers /healthz", "")
	}
	checkDevUI(&out, info.Dev, os.Getenv(devUIEnv) != "")
	checkGitHubSettings(ctx, &out, dir, cfg.tokenSource())
	reportServerFacts(ctx, &out, dir, cfg)
	checkDist(&out, dir)
	return finish(out)
}

// checkDevUI warns when development mode is on (SPEC.md §8): the running
// server is a --dev server, or this environment sets AGENTSMITH_DEV_UI.
// Nothing is reported when it is off.
func checkDevUI(out *serverChecks, running, env bool) {
	var on []string
	if running {
		on = append(on, "the running server is in --dev mode (sign-in by one-time link, no GitHub polling, live reload)")
	}
	if env {
		on = append(on, devUIEnv+" is set in this environment")
	}
	if len(on) > 0 {
		out.add("server.dev", api.CheckWarn, "development mode: "+strings.Join(on, "; ")+"; for a developer's own machine, never for production",
			"restart the server without --dev and unset "+devUIEnv)
	}
}

func finish(out serverChecks) api.DoctorReport {
	r := api.DoctorReport{OK: true, Checks: out}
	for _, c := range out {
		if c.Status == api.CheckFail {
			r.OK = false
		}
	}
	return r
}

// checkDataDir reports the data dir and credential file modes without
// changing them. It returns false when there is nothing more to check.
func checkDataDir(out *serverChecks, dir, initFix string) bool {
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		out.add("server.data_dir", api.CheckFail, dir+" does not exist; the server is not initialised", initFix)
		return false
	case err != nil:
		out.add("server.data_dir", api.CheckFail, "cannot read "+dir, "run as the server's service user, or pass --data-dir")
		return false
	case fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir():
		out.add("server.data_dir", api.CheckFail, dir+" must be a directory, not a symlink", "point --data-dir at the real directory")
		return false
	}
	if uid, ok := ownerUID(fi); ok && uid != geteuid() && geteuid() != 0 {
		owner := "<owner>"
		if uid, ok := ownerUID(fi); ok {
			owner = fmt.Sprintf("'#%d'", uid)
		}
		out.add("server.data_dir", api.CheckFail, dir+" is owned by another user",
			"run it as the owner: sudo -u "+owner+" agentsmith server doctor --data-dir "+cliutil.ShellQuote(dir))
		return false
	}
	var bad []string
	if fi.Mode().Perm() != 0o700 {
		bad = append(bad, fmt.Sprintf("%s is %04o (want 0700)", dir, fi.Mode().Perm()))
	}
	for _, name := range serverDataFiles {
		p := filepath.Join(dir, name)
		fi, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			out.add("server.data_dir", api.CheckFail, "cannot inspect "+p, "check the file as the server's service user")
			return false
		}
		if !fi.Mode().IsRegular() {
			out.add("server.data_dir", api.CheckFail, p+" is not a regular file", "verify the path and restore a regular file from a trusted copy")
			return false
		}
		if fi.Mode().Perm() != 0o600 {
			bad = append(bad, fmt.Sprintf("%s is %04o (want 0600)", name, fi.Mode().Perm()))
		}
	}
	if len(bad) > 0 {
		out.add("server.data_dir", api.CheckFail, strings.Join(bad, "; "),
			"chmod 700 "+cliutil.ShellQuote(dir)+" and chmod 600 the files in it (any other server command, such as `agentsmith server watch list --data-dir "+cliutil.ShellQuote(dir)+"`, tightens them)")
		return true
	}
	out.add("server.data_dir", api.CheckOK, dir+" is 0700, its files 0600", "")
	return true
}

func checkTransport(out *serverChecks, cfg Config) {
	switch {
	case cfg.transportRefused():
		out.add("server.transport", api.CheckFail, "refused: "+cfg.transportProblem(),
			"over an encrypted overlay, run `agentsmith server init --insecure-http --force`; otherwise configure --tls-cert/--tls-key and an https --public-url")
	case cfg.TLSCert != "":
		checkTLS(out, cfg)
	case cfg.transportProblem() != "":
		out.add("server.transport", api.CheckOK, "plain HTTP allowed by the admin ("+cfg.transportProblem()+"); keep it on an encrypted overlay", "")
	default:
		out.add("server.transport", api.CheckOK, "loopback only ("+cfg.Listen+")", "")
	}
}

func checkTLS(out *serverChecks, cfg Config) {
	pair, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
	if err != nil {
		out.add("server.transport", api.CheckFail, "TLS certificate or key cannot be loaded from "+cfg.TLSCert+" / "+cfg.TLSKey,
			"check both files exist, are readable by the server user and match")
		return
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		out.add("server.transport", api.CheckFail, "TLS certificate cannot be parsed", "replace "+cliutil.ShellQuote(cfg.TLSCert))
		return
	}
	left := time.Until(leaf.NotAfter)
	switch {
	case left <= 0:
		out.add("server.transport", api.CheckFail, "TLS certificate expired "+leaf.NotAfter.UTC().Format(time.RFC3339), "renew "+cliutil.ShellQuote(cfg.TLSCert)+" and restart the server")
	case left < 14*24*time.Hour:
		out.add("server.transport", api.CheckWarn, "TLS certificate expires "+leaf.NotAfter.UTC().Format(time.RFC3339), "renew "+cliutil.ShellQuote(cfg.TLSCert)+" soon")
	default:
		out.add("server.transport", api.CheckOK, "TLS on; certificate valid until "+leaf.NotAfter.UTC().Format(time.RFC3339), "")
	}
}

func checkGitHubSettings(ctx context.Context, out *serverChecks, dir string, src tokenSourceConfig) {
	st, closeSnapshot, err := store.OpenSnapshot(filepath.Join(dir, dbFileName))
	if err != nil {
		out.add("github.token", api.CheckFail, "cannot read the database: "+cliutil.Line(err), "start the server once (`agentsmith server run`), or re-run `agentsmith server init`")
		return
	}
	defer closeSnapshot()
	_, poll, err := st.GetSecret(ctx, store.SecretGitHubToken)
	if err != nil {
		out.add("github.token", api.CheckFail, "cannot read the GitHub token state", "check the database file")
		return
	}
	_, provision, _ := st.GetSecret(ctx, store.SecretGitHubProvisionToken)
	extra := "; no provision token (the poll token also registers runners)"
	if provision {
		extra = "; provision token configured"
	}
	if src.configured() {
		credential, err := urlCredential(ctx, st, src.URL)
		checkTokenSource(out, src, err == nil && credential != "")
	}
	if !poll && src.configured() {
		out.add("github.token", api.CheckOK, "no GitHub poll token; the GitHub App token source polls"+extra, "")
	} else if !poll {
		out.add("github.token", api.CheckWarn, "no GitHub poll token: jobs will not appear"+extra,
			"pipe a token to `agentsmith server github set-token` (Actions: read on the watched repos)")
	} else {
		out.add("github.token", api.CheckOK, "GitHub poll token configured"+extra, "")
	}
	settings, err := st.Settings(ctx)
	switch {
	case err != nil:
		out.add("github.watch", api.CheckFail, "cannot read settings", "check the database file")
	case len(settings.WatchedRepos) == 0:
		out.add("github.watch", api.CheckWarn, "no watched repos", "agentsmith server watch add owner/repo")
	default:
		out.add("github.watch", api.CheckOK, fmt.Sprintf("%d watched repo(s)", len(settings.WatchedRepos)), "")
	}
}

// checkTokenSource reports the GitHub App token source without asking it for a
// token (doctor only reads), and names neither the URL nor an argument.
func checkTokenSource(out *serverChecks, src tokenSourceConfig, credential bool) {
	const name, again = "github.token_source", "run `agentsmith server github token-source set` again"
	try := "; `agentsmith server github token-source check` asks it for one"
	if src.URL != "" {
		if !credential {
			out.add(name, api.CheckFail, "GitHub App tokens come from a URL, but no credential is stored for that URL", again)
			return
		}
		out.add(name, api.CheckOK, "GitHub App tokens come from a URL; its credential is stored"+try, "")
		return
	}
	if err := checkProgram(src.Command[0]); err != nil {
		out.add(name, api.CheckFail, err.Error(), "restore the program, or "+again)
		return
	}
	out.add(name, api.CheckOK, "GitHub App tokens come from a command"+try, "")
}

// checkDist reports whether /dl can serve installers to new machines.
func checkDist(out *serverChecks, dir string) {
	dist := filepath.Join(dir, "dist")
	var missing []string
	for _, name := range []string{"checksums.txt", "install.sh", "agentsmith-darwin-arm64", "agentsmith-darwin-amd64", "agentsmith-linux-amd64", "agentsmith-linux-arm64"} {
		fi, err := os.Lstat(filepath.Join(dist, name))
		if err != nil || !fi.Mode().IsRegular() {
			missing = append(missing, name)
		}
	}
	switch {
	case len(missing) == 0:
		out.add("server.dist", api.CheckOK, dist+" holds the installer and all four binaries", "")
	default:
		out.add("server.dist", api.CheckWarn, "missing from "+dist+": "+strings.Join(missing, ", ")+"; new machines cannot install from this server",
			"copy the release files (four binaries, checksums.txt, install.sh) into "+cliutil.ShellQuote(dist))
	}
}

// geteuid is os.Geteuid; replaceable in tests.
var geteuid = os.Geteuid

// refuseForeignRoot stops root from running command on a data dir another
// account owns: anything root left there (even a SQLite sidecar) would be root-owned
// and break that account's next server start.
func refuseForeignRoot(dir, command string) error {
	if geteuid() != 0 {
		return nil
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil // reported by the data_dir check
	}
	if uid, ok := ownerUID(fi); ok && uid != 0 {
		return cliutil.Errorf(cliutil.Failure, "refusing to run %s as root on a data dir owned by uid %d; run it as that account: sudo -u '#%d' agentsmith %[1]s --data-dir %[4]s", command, uid, uid, cliutil.ShellQuote(dir))
	}
	return nil
}

// reportServerFacts lists, as one ok line, what Settings no longer shows
// (SPEC §7): the join URL, the GitHub App in effect and where it comes
// from, the sync interval and the job history import window.
func reportServerFacts(ctx context.Context, out *serverChecks, dir string, cfg Config) {
	st, closeSnapshot, err := store.OpenSnapshot(filepath.Join(dir, dbFileName))
	if err != nil {
		return // checkGitHubSettings already reported it
	}
	defer closeSnapshot()
	settings, err := st.Settings(ctx)
	if err != nil {
		return
	}
	id, source := doctorApp(ctx, st, cfg)
	out.add("server.settings", api.CheckOK, serverFactsLine(cfg, settings, doctorCredential(ctx, st), id, source), "")
}

// doctorApp is the GitHub App Client ID in effect and its source, read
// from the snapshot: server.json, then a connection made with a Client ID
// set up in Settings, then the built-in app.
func doctorApp(ctx context.Context, st *store.Store, cfg Config) (string, string) {
	if cfg.GitHubAppClientID != "" {
		return cfg.GitHubAppClientID, "server.json"
	}
	if raw, found, err := st.GetSecret(ctx, store.SecretGitHubApp); err == nil && found {
		var c appCredential
		if json.Unmarshal([]byte(raw), &c) == nil && c.UIApp && c.ClientID != "" && c.ClientID != DefaultGitHubAppClientID {
			return c.ClientID, "set up in Settings"
		}
	}
	if DefaultGitHubAppClientID != "" {
		return DefaultGitHubAppClientID, "built in"
	}
	return "", ""
}

// doctorCredential is what the poller signs in with, read from the snapshot,
// as far as the limits in effect need it (pollCredential.userLogin).
func doctorCredential(ctx context.Context, st *store.Store) pollCredential {
	if _, found, err := st.GetSecret(ctx, store.SecretGitHubApp); err == nil && found {
		return pollCredential{Source: api.SourceApp}
	}
	token, _, _ := st.GetSecret(ctx, store.SecretGitHubToken)
	return pollCredential{Source: api.SourcePollToken, Token: token}
}

func serverFactsLine(cfg Config, s api.Settings, cred pollCredential, appID, appSource string) string {
	app := "none"
	if appID != "" {
		app = appID + " (" + appSource + ")"
	}
	// In effect, with the stored value beside it when that differs.
	every := fmt.Sprintf("%d s", cred.pollIntervalS(s.PollIntervalS))
	if cred.pollIntervalS(s.PollIntervalS) != s.PollIntervalS {
		every += fmt.Sprintf(" (set to %d s; a GitHub user's login syncs at most every %d s)", s.PollIntervalS, minUserPollIntervalS)
	}
	if cfg.tokenSource().configured() {
		app := pollCredential{Source: api.SourceAppToken}
		every = fmt.Sprintf("%d s with the GitHub App token (%d requests an hour at most), else %s",
			app.pollIntervalS(s.PollIntervalS), app.hourlyLimit(s.GitHubAppRequestsPerHour), every)
	}
	hourly := fmt.Sprintf("%d GitHub requests an hour", cred.hourlyLimit(s.GitHubRequestsPerHour))
	if s.GitHubRequestsPerHour == 0 {
		hourly += " (the default; none set)"
	}
	return fmt.Sprintf("join URL %s; GitHub App Client ID %s; GitHub sync every %s; at most %s; job history import window %d h",
		cfg.PublicURL, app, every, hourly, s.BackfillHours)
}
