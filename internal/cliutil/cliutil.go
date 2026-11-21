// Package cliutil holds what every agentsmith command shares for scripted
// use: the documented exit codes (SPEC.md §8), one-line errors, --json
// output and quiet flag parsing.
package cliutil

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// Exit codes. Stable: scripts and agents branch on them.
const (
	OK            = 0 // success
	Failure       = 1 // anything not listed below
	Usage         = 2 // bad command, flag or argument; nothing was changed
	NotConfigured = 3 // no agent.json enrollment or no server.json: run join / server init
	Unreachable   = 4 // the dashboard server could not be reached
	AuthRefused   = 5 // the server refused the join token or the agent credential
	CheckFailed   = 6 // doctor: at least one check failed
)

// codeNames are the error codes in the --json error object.
var codeNames = map[int]string{
	Failure:       "error",
	Usage:         "usage",
	NotConfigured: "not_configured",
	Unreachable:   "unreachable",
	AuthRefused:   "auth_refused",
	CheckFailed:   "check_failed",
}

// Error carries an exit code. Reported means the command already wrote its
// --json result to stdout, so no error object follows it.
type Error struct {
	Code     int
	Err      error
	Reported bool
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Errorf returns an error with the given exit code.
func Errorf(code int, format string, args ...any) error {
	return &Error{Code: code, Err: fmt.Errorf(format, args...)}
}

// Wrap gives err an exit code, keeping a more specific one already set.
func Wrap(code int, err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return err
	}
	return &Error{Code: code, Err: err}
}

// Usagef is a usage error (exit 2).
func Usagef(format string, args ...any) error { return Errorf(Usage, format, args...) }

// MarkReported marks err as already described by the JSON on stdout.
func MarkReported(err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		c := *e
		c.Reported = true
		return &c
	}
	return &Error{Code: Failure, Err: err, Reported: true}
}

// Code returns the exit code for err: 0 for nil and for a -h request.
func Code(err error) int {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return OK
	}
	var e *Error
	if errors.As(err, &e) && e.Code != OK {
		return e.Code
	}
	return Failure
}

// CodeName is the --json error code for an exit code.
func CodeName(code int) string {
	if n, ok := codeNames[code]; ok {
		return n
	}
	return "error"
}

// Line renders err as one line: newlines and runs of spaces collapse.
func Line(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

// Reported reports whether err's details are already in the --json output.
func Reported(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Reported
}

// WantsJSON reports whether --json appears among args (before any "--").
func WantsJSON(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "--json", "-json", "--json=true", "-json=true":
			return true
		}
	}
	return false
}

// WriteJSON writes v as one JSON object and a newline.
func WriteJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ErrorJSON is the stdout object for a failed --json command.
type ErrorJSON struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// NewErrorJSON builds the --json error object for err.
func NewErrorJSON(err error) ErrorJSON {
	var out ErrorJSON
	out.Error.Code = CodeName(Code(err))
	out.Error.Message = Line(err)
	return out
}

// Parse parses flags quietly. A parse error becomes a one-line usage error;
// -h prints the flag list to help and returns flag.ErrHelp (exit 0).
func Parse(fs *flag.FlagSet, args []string, help io.Writer) error {
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintf(help, "Usage of %s:\n", fs.Name())
		fs.SetOutput(help)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
		return err
	}
	if err != nil {
		return Usagef("%s: %v; run `agentsmith %s -h` for the flags", fs.Name(), err, strings.TrimPrefix(fs.Name(), "agentsmith "))
	}
	return nil
}

// ReadSecretFile reads a secret from a regular file of at most limit bytes
// and trims surrounding whitespace. It refuses symlinks, other file types and
// an empty result.
func ReadSecretFile(path string, limit int64) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", Errorf(Usage, "cannot open secret file %s: %v", path, errors.Unwrap(err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", Usagef("secret file %s must be a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(bufio.NewReader(f), limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(b)) > limit {
		return "", Usagef("secret file %s is longer than %d bytes", path, limit)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", Usagef("secret file %s is empty", path)
	}
	return s, nil
}

// WriteSecretFile writes secret and a newline to path with mode 0600. It
// refuses to follow a symlink and tightens an existing file's mode first.
func WriteSecretFile(path, secret string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", path, errors.Unwrap(err))
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return fmt.Errorf("%s must be a regular file", path)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return err
	}
	if _, err := f.WriteString(secret + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// IsTerminal reports whether f is a character device (an interactive TTY).
func IsTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
