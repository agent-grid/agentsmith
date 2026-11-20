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
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
)

const latestRelease = "https://api.github.com/repos/actions/runner/releases/latest"

type releaseAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
}

func Add(ctx context.Context, home string, spec api.RunnerSpec, token, checksum string, out io.Writer) error {
	if os.Geteuid() == 0 {
		return errors.New("runner add must run as the runner's non-root user")
	}
	count := spec.Count
	if count == 0 {
		count = 1
	}
	if !validRepo(spec.Repo) || count < 1 || count > 8 {
		return errors.New("runner add requires --repo owner/repo and a count between 1 and 8")
	}
	if len(spec.Labels) > 64 || (spec.NoDefaultLabels && len(spec.Labels) == 0) {
		return errors.New("provide 1 to 64 custom labels when default labels are disabled")
	}
	for _, label := range spec.Labels {
		if len(label) == 0 || len(label) > 256 || strings.ContainsAny(label, ",\r\n\x00") {
			return errors.New("invalid runner label")
		}
	}
	if token == "" || len(token) > 4096 || strings.ContainsAny(token, " \t\r\n\x00") {
		return errors.New("a valid runner registration token is required")
	}
	if err := config.EnsureHome(home); err != nil {
		return err
	}
	if _, err := config.Load(home); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cache := filepath.Join(home, "cache")
	runners := filepath.Join(home, "runners")
	for _, dir := range []string{cache, runners} {
		if err := config.EnsureHome(dir); err != nil {
			return err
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
		return err
	}
	expected, err := expectedDigest(asset, checksum)
	if err != nil {
		return err
	}
	archive, err := downloadRelease(ctx, client, cache, asset.URL)
	if err != nil {
		return err
	}
	defer os.Remove(archive)
	if err := verifyRelease(archive, expected); err != nil {
		return err
	}
	for i := 0; i < count; i++ {
		if err := installRunner(ctx, home, archive, version, spec, token, out); err != nil {
			return fmt.Errorf("runner %d of %d: %w", i+1, count, err)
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

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func installRunner(ctx context.Context, home, archive, version string, spec api.RunnerSpec, token string, out io.Writer) error {
	hostname, _ := os.Hostname()
	slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(hostname), "-"), "-")
	if slug == "" {
		slug = "runner"
	}
	slug = strings.TrimRight(slug[:min(40, len(slug))], "-")
	var suffix [2]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	name := slug + "-" + hex.EncodeToString(suffix[:])
	root := ManagedRoot(home, name)
	if err := os.Mkdir(root, 0700); err != nil {
		return fmt.Errorf("create exclusive runner directory: %w", err)
	}
	if err := extractArchive(archive, root); err != nil {
		os.RemoveAll(root)
		return fmt.Errorf("extract runner archive: %w", err)
	}
	if err := configureRunner(ctx, root, name, spec, token, out); err != nil {
		// Configuration can fail after contacting GitHub. Keep the directory
		// available without letting the keeper start an incomplete runner.
		return fmt.Errorf("configure %s: %w; runner directory retained", name, err)
	}
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.Managed = append(cfg.Managed, config.Managed{Name: name, Repo: spec.Repo, Version: version, Labels: spec.Labels})
		return nil
	}); err != nil {
		return fmt.Errorf("runner %s registered, but could not save it: %w", name, err)
	}
	fmt.Fprintf(out, "Managed runner added: %s\n", name)
	return nil
}

func configureRunner(ctx context.Context, root, name string, spec api.RunnerSpec, token string, out io.Writer) error {
	args := []string{"--unattended", "--url", "https://github.com/" + spec.Repo, "--name", name, "--work", "_work"}
	if len(spec.Labels) > 0 {
		args = append(args, "--labels", strings.Join(spec.Labels, ","))
	}
	if spec.NoDefaultLabels {
		args = append(args, "--no-default-labels")
	}

	return runConfig(ctx, root, args, token, out)
}

func unregisterRunner(ctx context.Context, root, token string, out io.Writer) error {
	return runConfig(ctx, root, []string{"remove", "--unattended"}, token, out)
}

func runConfig(ctx context.Context, root string, args []string, token string, out io.Writer) error {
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
	cmd := exec.CommandContext(ctx, script, args...)
	cmd.Dir = root
	cmd.Env = append(runnerEnv(), "ACTIONS_RUNNER_INPUT_TOKEN="+token)
	cmd.Stdout, cmd.Stderr = masked, masked
	cmd.WaitDelay = 2 * time.Second
	runErr := cmd.Run()
	if err := masked.flush(); err != nil {
		return errors.New("could not display runner configuration output")
	}
	if runErr != nil {
		if runtime.GOOS == "linux" && masked.missingDependencies {
			fmt.Fprintln(out, "Runner dependencies are missing. From the new runner directory, run sudo ./bin/installdependencies.sh.")
		}
		return errors.New("config.sh failed")
	}
	return nil
}

// maskedOutput retains possible token prefixes across writes from either stream.
type maskedOutput struct {
	out                 io.Writer
	token               string
	pending             string
	tail                string
	missingDependencies bool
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
	m.tail = message[max(0, len(message)-len(hint)+1):]
	_, err := io.WriteString(m.out, data)
	return err
}
