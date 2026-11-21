package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
)

const latestRelease = "https://api.github.com/repos/actions/runner/releases/latest"

type releaseAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
}

// Add creates spec.Count managed runners and returns the ones it saved,
// including those created before a later one failed.
func Add(ctx context.Context, home string, spec api.RunnerSpec, token, checksum string, out io.Writer) ([]api.AddedRunner, error) {
	if os.Geteuid() == 0 {
		return nil, errors.New("runner add must run as the runner's non-root user, not root; rerun it as that user")
	}
	count := spec.Count
	if count == 0 {
		count = 1
	}
	if !validRepo(spec.Repo) || count < 1 || count > 8 {
		return nil, cliutil.Usagef("runner add requires --repo owner/repo and a count between 1 and 8")
	}
	if err := validateLabels(spec); err != nil {
		return nil, cliutil.Wrap(cliutil.Usage, err)
	}
	if token == "" || len(token) > 4096 || strings.ContainsAny(token, " \t\r\n\x00") {
		return nil, cliutil.Usagef("a GitHub runner registration token is required: pipe it to --token -, or pass --token-file FILE")
	}
	if err := config.EnsureHome(home); err != nil {
		return nil, err
	}
	if _, err := config.Load(home); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	cache := filepath.Join(home, "cache")
	runners := filepath.Join(home, "runners")
	for _, dir := range []string{cache, runners} {
		if err := config.EnsureHome(dir); err != nil {
			return nil, err
		}
	}

	client := &http.Client{
		Timeout: 3 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 || req.URL.Scheme != "https" || req.URL.User != nil {
				return errors.New("unsafe GitHub runner release redirect")
			}
			return nil
		},
	}
	version, asset, err := resolveRelease(ctx, client)
	if err != nil {
		return nil, err
	}
	expected, err := expectedDigest(asset, checksum)
	if err != nil {
		return nil, err
	}
	archive, err := downloadRelease(ctx, client, cache, asset.URL)
	if err != nil {
		return nil, err
	}
	defer os.Remove(archive)
	if err := verifyRelease(archive, expected); err != nil {
		return nil, err
	}
	var added []api.AddedRunner
	for i := 0; i < count; i++ {
		name, err := installRunner(ctx, home, archive, version, spec, token, out)
		if err != nil {
			return added, fmt.Errorf("runner %d of %d: %w", i+1, count, err)
		}
		added = append(added, api.AddedRunner{Name: name, Repo: spec.Repo, Labels: spec.Labels, Version: version})
	}
	return added, nil
}

var customLabel = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*$`)

func validateLabels(spec api.RunnerSpec) error {
	if len(spec.Labels) > 64 || (spec.NoDefaultLabels && len(spec.Labels) == 0) {
		return errors.New("provide 1 to 64 custom labels when default labels are disabled")
	}
	for _, label := range spec.Labels {
		if len(label) > 256 || !customLabel.MatchString(label) {
			return errors.New("invalid runner label")
		}
	}
	return nil
}

var releaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func resolveRelease(ctx context.Context, client *http.Client) (string, releaseAsset, error) {
	var release struct {
		Tag    string         `json:"tag_name"`
		Assets []releaseAsset `json:"assets"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestRelease, nil)
	if err != nil {
		return "", releaseAsset{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return "", releaseAsset{}, errors.New("could not reach GitHub runner releases")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", releaseAsset{}, fmt.Errorf("GitHub runner release returned HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&release); err != nil {
		return "", releaseAsset{}, errors.New("could not decode GitHub runner release")
	}
	version := strings.TrimPrefix(release.Tag, "v")
	if !releaseVersion.MatchString(version) {
		return "", releaseAsset{}, errors.New("invalid GitHub runner release version")
	}
	osName := map[string]string{"darwin": "osx", "linux": "linux"}[runtime.GOOS]
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	name := fmt.Sprintf("actions-runner-%s-%s-%s.tar.gz", osName, arch, version)
	for _, asset := range release.Assets {
		if asset.Name == name {
			return version, asset, nil
		}
	}
	return "", releaseAsset{}, fmt.Errorf("GitHub runner release has no %s asset", name)
}

func expectedDigest(asset releaseAsset, checksum string) ([]byte, error) {
	if asset.Digest != "" {
		var ok bool
		checksum, ok = strings.CutPrefix(asset.Digest, "sha256:")
		if !ok {
			return nil, errors.New("unsupported release asset digest")
		}
	}
	if checksum == "" {
		return nil, errors.New("release asset has no digest; supply a trusted --sha256")
	}
	digest, err := hex.DecodeString(checksum)
	if err != nil || len(digest) != sha256.Size {
		return nil, errors.New("invalid SHA-256 digest")
	}
	return digest, nil
}

func downloadRelease(ctx context.Context, client *http.Client, cache, downloadURL string) (string, error) {
	u, err := url.Parse(downloadURL)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil ||
		!strings.HasPrefix(u.Path, "/actions/runner/releases/download/") {
		return "", errors.New("unexpected GitHub runner download URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", errors.New("invalid runner download request")
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("runner download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("runner download returned HTTP %d", resp.StatusCode)
	}

	file, err := os.CreateTemp(cache, "runner-*.tar.gz")
	if err != nil {
		return "", err
	}
	defer file.Close()
	const limit = 512 << 20
	n, err := io.Copy(file, io.LimitReader(resp.Body, limit+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || n > limit {
		os.Remove(file.Name())
		return "", errors.New("could not save runner archive within size limit")
	}
	return file.Name(), nil
}

func verifyRelease(path string, expected []byte) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(hash.Sum(nil), expected) != 1 {
		return errors.New("runner archive SHA-256 mismatch")
	}
	return nil
}

var errRunnerDependencies = errors.New("runner dependencies are missing")
var errRunnerSettings = errors.New("config.sh did not create a regular .runner file")

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func installRunner(ctx context.Context, home, archive, version string, spec api.RunnerSpec, token string, out io.Writer) (string, error) {
	hostname, _ := os.Hostname()
	slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(hostname), "-"), "-")
	if slug == "" {
		slug = "runner"
	}
	slug = strings.TrimRight(slug[:min(40, len(slug))], "-")
	var suffix [2]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	name := slug + "-" + hex.EncodeToString(suffix[:])
	root := ManagedRoot(home, name)
	if err := os.Mkdir(root, 0700); err != nil {
		return "", fmt.Errorf("create exclusive runner directory: %w", err)
	}
	if err := extractArchive(archive, root); err != nil {
		return "", errors.Join(fmt.Errorf("extract runner archive: %w", err), os.RemoveAll(root))
	}
	if err := configureRunner(ctx, root, name, spec, token, out); err != nil {
		configErr := fmt.Errorf("configure %s: %w", name, err)
		_, settingsErr := os.Lstat(filepath.Join(root, ".runner"))
		var exit runnerConfigExit
		if !errors.Is(settingsErr, os.ErrNotExist) || errors.Is(err, errRunnerSettings) || errors.As(err, &exit) {
			printRegistrationRecovery(out, spec.Repo, name)
		}
		if !errors.Is(settingsErr, os.ErrNotExist) {
			fmt.Fprintf(out, "Kept runner directory %q for recovery. No managed entry was saved.\n", root)
			return "", configErr
		}
		if errors.Is(err, errRunnerDependencies) {
			fmt.Fprintf(out, "From the retained runner directory %q, run sudo ./bin/installdependencies.sh.\n", root)
			return "", configErr
		}
		return "", errors.Join(configErr, os.RemoveAll(root))
	}
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.Managed = append(cfg.Managed, config.Managed{Name: name, Repo: spec.Repo, Version: version, Labels: spec.Labels})
		return nil
	}); err != nil {
		printRegistrationRecovery(out, spec.Repo, name)
		return "", fmt.Errorf("runner %s registered, but could not save it: %w", name, err)
	}
	fmt.Fprintf(out, "Managed runner added: %s\n", name)
	return name, nil
}

func printRegistrationRecovery(out io.Writer, repo, name string) {
	fmt.Fprintf(out, "Runner %q may be registered on GitHub. Remove it in %s → Settings → Actions → Runners.\n", name, repo)
}

func configureRunner(ctx context.Context, root, name string, spec api.RunnerSpec, token string, out io.Writer) error {
	args := []string{"--unattended", "--url", "https://github.com/" + spec.Repo, "--name", name, "--work", "_work"}
	if len(spec.Labels) > 0 {
		args = append(args, "--labels", strings.Join(spec.Labels, ","))
	}
	if spec.NoDefaultLabels {
		args = append(args, "--no-default-labels")
	}

	if err := runConfig(ctx, root, args, token, out); err != nil {
		return err
	}
	if info, err := os.Lstat(filepath.Join(root, ".runner")); err != nil || !info.Mode().IsRegular() {
		return errRunnerSettings
	}
	return nil
}

func unregisterRunner(ctx context.Context, root, token string, out io.Writer) error {
	// Upstream accepts the removal token through the environment and doesn't
	// allow --unattended on remove. The child has no interactive stdin.
	if err := runConfig(ctx, root, []string{"remove"}, token, out); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(root, ".runner")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("config.sh remove did not clear .runner")
	}
	return nil
}

type runnerConfigExit struct{ error }

func (e runnerConfigExit) Unwrap() error { return e.error }

func runConfig(ctx context.Context, root string, args []string, token string, out io.Writer) (err error) {
	if token == "" || len(token) > 4096 || strings.ContainsAny(token, " \t\r\n\x00") {
		return errors.New("invalid runner token")
	}
	script := filepath.Join(root, "config.sh")
	if info, err := os.Lstat(script); err != nil || !info.Mode().IsRegular() {
		return errors.New("runner archive does not contain a regular config.sh")
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	masked := &maskedOutput{out: out, token: token}
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", `umask 077; exec "$@"`, "agentsmith", script}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killStartedGroup(cmd) }
	cmd.Dir = root
	cmd.Env = append(runnerEnv(), "ACTIONS_RUNNER_INPUT_TOKEN="+token)
	cmd.Stdout, cmd.Stderr = masked, masked
	cmd.WaitDelay = 2 * time.Second
	runErr := cmd.Run()
	// A child that received the token can register before saving .runner.
	defer func() {
		if err != nil && cmd.ProcessState != nil && !cmd.ProcessState.Success() {
			err = runnerConfigExit{err}
		}
	}()
	if errors.Is(runErr, exec.ErrWaitDelay) {
		_ = killStartedGroup(cmd)
	}
	if err := masked.flush(); err != nil {
		return errors.New("could not display runner configuration output")
	}
	if masked.unrecognizedArgument {
		return errors.New("config.sh reported an unrecognized command or argument")
	}
	if runErr != nil {
		if runtime.GOOS == "linux" && masked.missingDependencies {
			return errRunnerDependencies
		}
		return errors.New("config.sh failed")
	}
	return nil
}

// maskedOutput retains possible token prefixes across writes from either stream.
type maskedOutput struct {
	out                  io.Writer
	token                string
	pending              string
	tail                 string
	missingDependencies  bool
	unrecognizedArgument bool
}

func (m *maskedOutput) Write(p []byte) (int, error) {
	data := m.pending + string(p)
	var masked strings.Builder
	for {
		before, after, found := strings.Cut(data, m.token)
		if !found {
			break
		}
		masked.WriteString(before)
		masked.WriteString("[redacted]")
		data = after
	}
	keep := min(len(data), len(m.token)-1)
	for keep > 0 && !strings.HasPrefix(m.token, data[len(data)-keep:]) {
		keep--
	}
	masked.WriteString(data[:len(data)-keep])
	m.pending = data[len(data)-keep:]
	return len(p), m.output(masked.String())
}

func (m *maskedOutput) flush() error {
	return m.output(m.pending)
}

func (m *maskedOutput) output(data string) error {
	hint := "installdependencies.sh"
	message := m.tail + strings.ToLower(data)
	m.missingDependencies = m.missingDependencies || strings.Contains(message, hint)
	m.unrecognizedArgument = m.unrecognizedArgument || strings.Contains(message, "unrecognized command") || strings.Contains(message, "unrecognized argument") || strings.Contains(message, "does not recognize the command-line")
	m.tail = message[max(0, len(message)-len("does not recognize the command-line")+1):]
	_, err := io.WriteString(m.out, data)
	return err
}
