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
	"regexp"
	"strings"
	"syscall"
	"unsafe"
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

// Parse parses flags quietly. A parse error becomes a one-line usage error
// that names the flag but never repeats a value (it may be a secret); -h
// prints the flag list to help and returns flag.ErrHelp (exit 0).
//
// Under --json, help goes to stderr so stdout only ever holds JSON.
func Parse(fs *flag.FlagSet, args []string, stdout, stderr io.Writer) error {
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		help := stdout
		if WantsJSON(args) {
			help = stderr
		}
		fmt.Fprintf(help, "Usage of %s:\n", fs.Name())
		fs.SetOutput(help)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
		return err
	}
	if err != nil {
		return Usagef("%s: %s; run `agentsmith %s -h` for the flags", fs.Name(), flagProblem(fs, err), strings.TrimPrefix(fs.Name(), "agentsmith "))
	}
	return nil
}

// flagNameRE finds a flag name in the flag package's error text.
var flagNameRE = regexp.MustCompile(`-([A-Za-z0-9][A-Za-z0-9-]*)`)

// flagProblem describes a flag error using only names the FlagSet defines.
// Raw input (an unknown flag, a value, malformed syntax) is never repeated:
// it may be a secret typed in the wrong place.
func flagProblem(fs *flag.FlagSet, err error) string {
	msg := err.Error()
	known := ""
	for _, m := range flagNameRE.FindAllStringSubmatch(msg, -1) {
		if fs.Lookup(m[1]) != nil {
			known = "--" + m[1]
		}
	}
	switch {
	case strings.HasPrefix(msg, "flag needs an argument") && known != "":
		return known + " needs a value"
	case strings.HasPrefix(msg, "invalid ") && known != "":
		return "invalid value for " + known
	case strings.HasPrefix(msg, "flag provided but not defined"):
		return "unknown flag"
	}
	return "invalid flag syntax"
}

// ReadSecretFile reads a secret from a regular file of at most limit bytes
// and trims surrounding whitespace. It refuses symlinks, other file types, a
// file group or others can access, and an empty result. It never repeats the
// path in an error (a secret may have been passed by mistake).
func ReadSecretFile(path string, limit int64) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", Usagef("cannot open the secret file: %v; give the path of a regular file you can read", errors.Unwrap(err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", Usagef("the secret file must be a regular file, not a symlink, device or pipe")
	}
	// Checked on the opened descriptor, so the file cannot be swapped after.
	if fi.Mode().Perm()&0o077 != 0 {
		return "", Usagef("the secret file is accessible to group or others (mode %04o); run `chmod 600 <file>` and retry", fi.Mode().Perm())
	}
	b, err := io.ReadAll(io.LimitReader(bufio.NewReader(f), limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(b)) > limit {
		return "", Usagef("the secret file is longer than %d bytes", limit)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", Usagef("the secret file is empty")
	}
	return s, nil
}

// CheckNewSecretPath fails unless path names nothing yet, so a command can
// refuse before it changes anything. WriteSecretFile checks again.
func CheckNewSecretPath(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return Usagef("the password file already exists; remove it or give a new path (it is never overwritten)")
	} else if !errors.Is(err, os.ErrNotExist) {
		return Usagef("cannot use the password file path: %v", errors.Unwrap(err))
	}
	return nil
}

// WriteSecretFile writes secret and a newline to a new file at path, mode
// 0600. It never writes through an existing directory entry: a planted file,
// a hard link or a symlink there is refused (O_CREAT|O_EXCL|O_NOFOLLOW), so
// no descriptor opened earlier can see the secret. On failure the partial
// file is removed.
func WriteSecretFile(path, secret string) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, os.ErrExist) {
		return Usagef("the password file already exists; remove it or give a new path (it is never overwritten)")
	}
	if err != nil {
		return fmt.Errorf("cannot create the password file: %v", errors.Unwrap(err))
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(path)
		}
	}()
	// The umask can only remove bits; make the mode exact on our own fd.
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if _, err := f.WriteString(secret + "\n"); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return f.Close()
}

// IsTerminal reports whether f is an interactive terminal: the terminal
// ioctl succeeds on it (isatty). /dev/null and other character devices are
// not terminals.
func IsTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(ioctlReadTermios), uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// shellSafe matches arguments a POSIX shell takes literally.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)

// ShellQuote quotes s as one POSIX shell word, so a suggested command can be
// pasted safely whatever the path or name holds.
func ShellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
