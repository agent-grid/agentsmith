package cliutil

import (
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
)

func printHelp(args []string, stdout, stderr io.Writer, usage string) error {
	if WantsJSON(args) {
		stdout = stderr
	}
	fmt.Fprintln(stdout, usage)
	return flag.ErrHelp
}

// HelpOrUsage handles a missing or unknown subcommand or an explicit help request.
func HelpOrUsage(args []string, stdout, stderr io.Writer, usage string) error {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" || arg == "help" {
			return printHelp(args, stdout, stderr, usage)
		}
		if !WantsJSON([]string{arg}) {
			break
		}
	}
	return Usagef("usage: %s", usage)
}

// ParseOptions is for commands with named, value-taking options only.
// Check for help before consuming values (including a missing value just
// before --help). Never include a value or a flag parser error in output.
func ParseOptions(fs *flag.FlagSet, args []string, stdout, stderr io.Writer, usage string, repeatable ...string) error {
	if (len(args) == 1 && args[0] == "help") || slices.Contains(args, "-h") || slices.Contains(args, "--help") {
		return printHelp(args, stdout, stderr, usage)
	}
	seen := make(map[string]bool)
	for len(args) > 0 {
		opt, ok := strings.CutPrefix(args[0], "-")
		args = args[1:]
		name, value, inline := strings.Cut(strings.TrimPrefix(opt, "-"), "=")
		if !ok || fs.Lookup(name) == nil || seen[name] && !slices.Contains(repeatable, name) {
			return Usagef("usage: %s", usage)
		}
		if !inline {
			if len(args) == 0 || strings.HasPrefix(args[0], "-") {
				return Usagef("--%s needs a value", name)
			}
			value, args = args[0], args[1:]
		}
		if value == "" || fs.Set(name, value) != nil {
			return Usagef("invalid value for --%s", name)
		}
		seen[name] = true
	}
	return nil
}
