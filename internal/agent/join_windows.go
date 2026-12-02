package agent

import (
	"context"
	"io"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

// JoinService enrolls under the SCM service account using the installer pipe.
func JoinService(ctx context.Context, url string, allowHTTP bool, input io.Reader) error {
	home, err := config.Home()
	if err != nil {
		return err
	}
	args := []string{url, "-"}
	if allowHTTP {
		args = append(args, "--allow-http")
	}
	return join(ctx, home, args, streams{stdin: input, stdout: io.Discard, stderr: io.Discard, observeOnly: true})
}
