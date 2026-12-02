package upgrade

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/version"
)

// The decisions every platform shares (SPEC.md §9.1 steps 3 and 4): which
// server, which file of its manifest, and whether the installed build may be
// replaced by it. They print nothing; a refusal carries its exit code.

// refusal is a decision that stops the run with code and msg.
type refusal struct {
	code int
	msg  string
}

func (e *refusal) Error() string { return e.msg }

func refuse(code int, format string, a ...any) *refusal {
	return &refusal{code: code, msg: fmt.Sprintf(format, a...)}
}

// pickServer is step 3. privileged (root, or an elevated Windows prompt)
// takes neither the address, nor the plain-HTTP approval from agent.json,
// which the account that runs CI jobs can write. cfg is agent.json when
// readable.
func pickServer(opts Options, privileged bool, cfg *config.Config, rootHint string) (*url.URL, bool, *refusal) {
	var serverURL string
	allowHTTP := opts.AllowHTTP
	switch {
	case privileged:
		if opts.Server == "" {
			return nil, false, refuse(ExitUsage, "%s", rootHint)
		}
		serverURL = opts.Server
	case cfg != nil:
		serverURL, allowHTTP = cfg.ServerURL, cfg.AllowHTTP
		if opts.Server != "" {
			allowHTTP = allowHTTP || opts.AllowHTTP
		}
	default:
		serverURL = opts.Server
	}
	if serverURL == "" {
		return nil, false, refuse(ExitRefused, "no server: this machine is not enrolled; pass --server URL")
	}
	base, err := serverBase(serverURL, allowHTTP)
	if err != nil {
		return nil, false, refuse(ExitRefused, "%v", err)
	}
	if opts.Server != "" {
		given, err := serverBase(opts.Server, allowHTTP)
		if err != nil {
			return nil, false, refuse(ExitRefused, "%v", err)
		}
		if cfg != nil && cfg.ServerURL != "" {
			enrolled, err := serverBase(cfg.ServerURL, true)
			if err != nil || !sameServer(given, enrolled) {
				return nil, false, refuse(ExitRefused, "--server is not the server this machine is enrolled with; upgrade follows the enrolled server")
			}
		}
		base = given
	}
	return base, allowHTTP, nil
}

// offer is the server's build for this OS and arch.
type offer struct {
	client  *http.Client
	base    *url.URL
	file    *api.ManifestFile
	want    string // the manifest's SHA-256, lower case
	version string // the manifest's version, checked with version.Untrusted
}

// manifestName is the file of the manifest for goos/goarch. A Windows build
// carries .exe (SPEC.md §3.6).
func manifestName(goos, goarch string) string {
	name := "agentsmith-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// readOffer is step 4 up to the decision: read the manifest, check
// --sha256 first, then dist and the file.
func readOffer(ctx context.Context, client *http.Client, base *url.URL, goos, goarch string, opts Options) (*offer, *refusal) {
	m, err := fetchManifest(ctx, client, base)
	if err != nil {
		return nil, refuse(ExitRefused, "%v", err)
	}
	name := manifestName(goos, goarch)
	var file *api.ManifestFile
	for i := range m.Files {
		if m.Files[i].Name == name {
			file = &m.Files[i]
		}
	}
	want := ""
	if file != nil {
		want = strings.ToLower(file.SHA256)
	}
	// --sha256 is checked first, on every path.
	if opts.SHA256 != "" && opts.SHA256 != want {
		return nil, refuse(ExitRefused, "the server's %s does not have the SHA-256 given with --sha256; nothing changed", name)
	}
	if m.Dist != api.DistCurrent {
		return nil, refuse(ExitRefused, "the server's dist/ is %s, so it offers no binary to upgrade to; nothing changed", version.Untrusted(m.Dist))
	}
	if file == nil || !hexDigest.MatchString(want) || file.Size <= 0 || file.Size > maxBinary {
		return nil, refuse(ExitRefused, "the server offers no %s; nothing changed", name)
	}
	return &offer{client: client, base: base, file: file, want: want, version: version.Untrusted(m.Version)}, nil
}

// checkOrder is the downgrade rule. installed is version.Invalid when the
// file did not answer `version` like agentsmith. note receives the one line
// printed when the order is unknown.
func checkOrder(installed, serverVersion, binary string, opts Options, draining func() bool, note func(string)) *refusal {
	if installed == version.Invalid && !opts.Force {
		// The file did not answer `version` like an agentsmith binary, so it
		// may not be one: no downgrade rule can apply and no flag but an
		// explicit --force replaces it.
		return refuse(ExitRefused, "%s did not answer `version` like an agentsmith binary; nothing changed. Check that this is the installed agent", binary)
	}
	// Only a server build older than the installed one needs
	// --allow-downgrade. Builds stamped with a bare commit cannot be ordered;
	// they proceed, because the bytes are pinned by the manifest's SHA-256
	// (and --sha256 when given).
	switch version.Compare(installed, serverVersion) {
	case version.Newer:
		if !opts.AllowDowngrade {
			return refuse(ExitRefused, "the server's build (%s) is older than the installed one (%s); pass --allow-downgrade to install it anyway", serverVersion, installed)
		}
		if draining() && !opts.Force {
			return refuse(ExitRefused, "this machine is draining; --allow-downgrade needs --force here")
		}
	case version.Older:
	default:
		note(fmt.Sprintf("the order of %s and %s is unknown; the download's integrity is proven by its SHA-256", installed, serverVersion))
	}
	return nil
}

// parseVersionOutput reads `agentsmith <version>` from a `version` run.
func parseVersionOutput(out string) (string, bool) {
	v, ok := strings.CutPrefix(strings.TrimSpace(out), "agentsmith ")
	if !ok {
		return "", false
	}
	return version.Untrusted(strings.TrimSpace(v)), true
}
