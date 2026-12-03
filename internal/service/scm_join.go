package service

import (
	"flag"
	"io"
	"strings"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// windowsJoinServiceArgs maps the public join flags onto service enroll.
func windowsJoinServiceArgs(args []string) ([]string, error) {
	const usage = "usage: agentsmith join URL [- | --join-token-file FILE] [--allow-http]"
	if len(args) == 0 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		return nil, cliutil.Usagef("%s", usage)
	}
	url := args[0]
	args = args[1:]
	stdin := len(args) != 0 && args[0] == "-"
	if stdin {
		args = args[1:]
	}
	flags := flag.NewFlagSet("join", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	file := flags.String("join-token-file", "", "")
	legacyFile := flags.String("token-file", "", "")
	allowHTTP := flags.Bool("allow-http", false, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || (*file != "" && *legacyFile != "") {
		return nil, cliutil.Usagef("%s", usage)
	}
	if *file == "" {
		*file = *legacyFile
	}
	if *file == "" && !stdin {
		return nil, cliutil.Usagef("%s", usage)
	}
	enroll := []string{"--join", url}
	if *file != "" {
		enroll = append(enroll, "--join-token-file", *file)
	}
	if *allowHTTP {
		enroll = append(enroll, "--allow-http")
	}
	return enroll, nil
}
