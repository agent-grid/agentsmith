package mcpbridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
)

// saved is the token file: the token and the dashboard it was checked
// against, so it is never sent to another address.
type saved struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

func tokenPath(home string) string { return filepath.Join(home, ".config", "agentsmith", "mcp-token") }

// readSaved reads the token file under the private-file rules: a regular
// file, not a symlink, not readable by group or others.
func readSaved(home string) (saved, error) {
	p := tokenPath(home)
	if _, err := os.Lstat(p); err != nil {
		return saved{}, err
	}
	raw, err := cliutil.ReadSecretFile(p, 4<<10)
	if err != nil {
		return saved{}, err
	}
	var s saved
	if err := json.Unmarshal([]byte(raw), &s); err != nil || s.URL == "" || s.Token == "" {
		return saved{}, cliutil.Usagef("the saved token file is damaged; run `agentsmith mcp login <dashboard-url>` again")
	}
	return s, nil
}

// writeSaved replaces the token file by rename: a new 0600 file in a 0700
// directory, written and synced, then renamed over the old one. A symlink
// at the target or the directory is refused, never followed.
func writeSaved(home string, s saved) error {
	p := tokenPath(home)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return fmt.Errorf("cannot create the config directory: %v", errors.Unwrap(err))
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("cannot create the config directory: %v", errors.Unwrap(err))
	}
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		return cliutil.Usagef("%s must be a directory, not a symlink", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return cliutil.Usagef("%s is accessible to group or others (mode %04o); run `chmod 700 %s` and retry", dir, fi.Mode().Perm(), cliutil.ShellQuote(dir))
	}
	if fi, err := os.Lstat(p); err == nil && !fi.Mode().IsRegular() {
		return cliutil.Usagef("%s is not a regular file (a symlink?); remove it and retry", p)
	}
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".mcp-token."+hex.EncodeToString(b))
	f, err := platform.OpenNoFollow(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("cannot write the token file: %v", errors.Unwrap(err))
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	data, _ := json.Marshal(s)
	if _, err := f.Write(append(data, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return fmt.Errorf("cannot replace the token file: %v", errors.Unwrap(err))
	}
	ok = true
	return nil
}

// login reads a token, checks it with one tools/list call and saves it for
// this dashboard.
func login(args []string, env Env) error {
	o, err := parseArgs(args, false)
	if err != nil {
		return err
	}
	var tok string
	if env.StdinTTY != nil && env.StdinTTY() {
		if env.ReadHidden == nil {
			return cliutil.Usagef("no terminal to read the token from; pipe it on stdin")
		}
		if tok, err = env.ReadHidden("API token (shown once in Settings → Connect an agent): "); err != nil {
			return err
		}
	} else {
		line, err := bufio.NewReader(io.LimitReader(env.Stdin, tokenLimit+2)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		tok = line
	}
	if tok, err = checkToken(strings.TrimSpace(tok)); err != nil {
		return err
	}
	if err := checkWithDashboard(o, env, tok); err != nil {
		return err
	}
	if err := writeSaved(env.Home, saved{URL: key(o.url), Token: tok}); err != nil {
		return err
	}
	fmt.Fprintln(env.Stdout, "Token saved; this dashboard answers read-only MCP calls.")
	fmt.Fprintf(env.Stdout, "Next: add `agentsmith mcp %s` to your MCP client.\n", o.url)
	return nil
}

// checkWithDashboard makes one tools/list call with the token.
func checkWithDashboard(o opts, env Env, tok string) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url.JoinPath("mcp").String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := env.httpClient(o.url).Do(req)
	if err != nil {
		return cliutil.Errorf(cliutil.Unreachable, "the dashboard did not answer at %s; check the address", o.url)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return cliutil.Errorf(cliutil.AuthRefused, "the dashboard refused this token (unknown, expired or revoked); nothing was saved")
	case resp.StatusCode == http.StatusNotFound:
		return cliutil.Errorf(cliutil.Unreachable, "no MCP endpoint at %s/mcp; is this an Agent Smith dashboard of a version with MCP?", o.url)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("the dashboard answered HTTP %d; nothing was saved", resp.StatusCode)
	}
	var r struct {
		Result struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	if json.Unmarshal(data, &r) != nil || len(r.Result.Tools) == 0 {
		return errors.New("the dashboard's answer was not an MCP tool list; nothing was saved")
	}
	return nil
}

// readHiddenTTY prompts on /dev/tty and reads one line with echo off, using
// stty as install.sh does, so no terminal library is needed.
func readHiddenTTY(prompt string) (string, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", cliutil.Usagef("no terminal to read the token from; pipe it on stdin")
	}
	defer tty.Close()
	stty := func(arg string) error {
		// By full path, never through PATH.
		for _, p := range []string{"/bin/stty", "/usr/bin/stty"} {
			if _, err := os.Stat(p); err == nil {
				cmd := exec.Command(p, arg)
				cmd.Stdin = tty
				return cmd.Run()
			}
		}
		return errors.New("stty not found")
	}
	if err := stty("-echo"); err != nil {
		return "", cliutil.Usagef("cannot turn terminal echo off; pipe the token on stdin instead")
	}
	// Ctrl-C at the prompt must not leave the terminal without echo.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	defer func() {
		signal.Stop(sig)
		close(done)
		_ = stty("echo")
		fmt.Fprintln(tty)
	}()
	go func() {
		select {
		case <-sig:
			_ = stty("echo")
			fmt.Fprintln(tty)
			os.Exit(130)
		case <-done:
		}
	}()
	fmt.Fprint(tty, prompt)
	line, err := bufio.NewReader(io.LimitReader(tty, tokenLimit+2)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return line, nil
}
