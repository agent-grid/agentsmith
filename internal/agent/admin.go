package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runner"
)

func dispatchAdmin(ctx context.Context, home string, q runner.AdminRequest) (r runner.AdminReply, err error) {
	var out bytes.Buffer
	switch q.Op {
	case "join":
		args := []string{q.URL, "-"}
		if q.Check {
			args = []string{"--check", q.URL}
		}
		if q.AllowHTTP {
			args = append(args, "--allow-http")
		}
		if q.DisplayName != "" {
			args = append(args, "--name", q.DisplayName)
		}
		if q.ReEnroll {
			args = append(args, "--re-enroll")
		}
		if q.JSON {
			args = append(args, "--json")
		}
		err = join(ctx, home, args, streams{stdin: strings.NewReader(q.Token + "\n"), stdout: &out, stderr: io.Discard})
	case "undrain":
		err = undrain(home, nil, &out)
	case "add":
		r.Added, err = runner.Add(ctx, home, q.Spec, nil, q.Token, q.Digest, io.Discard)
	case "remove":
		err = runner.RemoveIdle(ctx, home, q.Name, q.Token, io.Discard)
	case "list":
		cfg, e := config.Load(home)
		if e != nil {
			return r, e
		}
		scan, e := runner.ScanProcesses(ctx)
		if e != nil {
			return r, e
		}
		local := runner.Snapshot(home, cfg, scan.Processes)
		if q.JSON {
			err = cliutil.WriteJSON(&out, api.List[api.LocalRunner]{Items: runner.ToAPI(local)})
		} else {
			runner.PrintTable(&out, home, local)
		}
	default:
		return r, errors.New("unknown admin operation")
	}
	r.Output = out.String()
	return r, err
}
