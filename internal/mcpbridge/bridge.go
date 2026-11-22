// Package mcpbridge is `agentsmith mcp`: a stdio bridge from an MCP client
// to a dashboard's POST /mcp (SPEC.md §5.5), and `agentsmith mcp login`,
// which stores a read-only API token for one dashboard.
//
// The bridge only reads stdin and writes stdout: it never opens a listener.
// stdout carries protocol messages only; logs go to stderr, redacted.
package mcpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/redact"
)

// Limits.
const (
	requestTimeout = 30 * time.Second
	maxLine        = 64 << 10  // one message from the client (the server's limit)
	maxResponse    = 256 << 10 // one answer from the dashboard
	tokenLimit     = 256
	envToken       = "AGENTSMITH_MCP_TOKEN"
)

const usage = `usage: agentsmith mcp <dashboard-url> [--token-file F] [--allow-http]
       agentsmith mcp login <dashboard-url> [--allow-http]`

// Env is what the commands read from the process, so tests can replace it.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Getenv         func(string) string
	Home           string
	// StdinTTY reports whether stdin is a terminal; ReadHidden reads one
	// line from the terminal with echo off.
	StdinTTY   func() bool
	ReadHidden func(prompt string) (string, error)
	// Client overrides the HTTP clients (tests).
	Client *http.Client
}

// OSEnv is the real process environment.
func OSEnv() Env {
	home, _ := os.UserHomeDir()
	return Env{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv, Home: home,
		StdinTTY:   func() bool { return cliutil.IsTerminal(os.Stdin) },
		ReadHidden: readHiddenTTY,
	}
}

// Main runs `agentsmith mcp …`.
func Main(args []string, env Env) error {
	if len(args) > 0 && args[0] == "login" {
		return login(args[1:], env)
	}
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprintln(env.Stdout, usage)
		return nil
	}
	return bridge(args, env)
}

type opts struct {
	url       *url.URL
	tokenFile string
	allowHTTP bool
}

// parseArgs takes one URL and the flags, in any order. A token is never
// taken as an argument.
func parseArgs(args []string, withTokenFile bool) (opts, error) {
	var o opts
	var raw string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--allow-http":
			o.allowHTTP = true
		case withTokenFile && (a == "--token-file" || strings.HasPrefix(a, "--token-file=")):
			if v, ok := strings.CutPrefix(a, "--token-file="); ok {
				o.tokenFile = v
			} else if i+1 < len(args) {
				i++
				o.tokenFile = args[i]
			} else {
				return o, cliutil.Usagef("--token-file needs a path")
			}
		case strings.HasPrefix(a, "ask_"):
			// Never echo it: it is a token.
			return o, cliutil.Usagef("a token is never an argument: use `agentsmith mcp login`, --token-file or %s", envToken)
		case strings.HasPrefix(a, "-"):
			return o, cliutil.Usagef("unknown flag\n%s", usage)
		case raw == "":
			raw = a
		default:
			return o, cliutil.Usagef("one dashboard URL only\n%s", usage)
		}
	}
	if raw == "" {
		return o, cliutil.Usagef("%s", usage)
	}
	u, err := ParseDashboardURL(raw, o.allowHTTP)
	if err != nil {
		return o, err
	}
	o.url = u
	return o, nil
}

// ParseDashboardURL checks the dashboard address as `join` does: https, or
// plain http to loopback, or plain http with --allow-http (an encrypted
// overlay only). No credentials, query or fragment. A trailing "/mcp" is
// accepted and dropped.
func ParseDashboardURL(raw string, allowHTTP bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.ForceQuery || u.RawQuery != "" ||
		u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, cliutil.Usagef("the dashboard URL must be http(s)://host[:port] without credentials, query or fragment")
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/mcp")
	u.RawPath = ""
	if u.Scheme == "http" && !allowHTTP && !loopback(u.Hostname()) {
		return nil, cliutil.Usagef("plain HTTP to a non-loopback dashboard needs --allow-http (on an encrypted network such as Tailscale only); prefer https")
	}
	return u, nil
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.Unmap().IsLoopback()
}

// key is the dashboard identity a saved token is tied to.
func key(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + u.Path
}

// httpClient follows no redirect, and plain HTTP bypasses proxies.
func (e Env) httpClient(u *url.URL) *http.Client {
	if e.Client != nil {
		return e.Client
	}
	c := &http.Client{Timeout: requestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if u.Scheme == "http" {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil
		c.Transport = t
	}
	return c
}

func logger(w io.Writer) *slog.Logger {
	return slog.New(redact.NewHandler(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo})))
}

// resolveToken finds the token: --token-file, else AGENTSMITH_MCP_TOKEN, else
// the saved token when it was saved for this dashboard.
func resolveToken(o opts, env Env) (string, error) {
	if o.tokenFile != "" {
		tok, err := cliutil.ReadSecretFile(o.tokenFile, tokenLimit)
		if err != nil {
			return "", err
		}
		return checkToken(tok)
	}
	if tok := strings.TrimSpace(env.Getenv(envToken)); tok != "" {
		return checkToken(tok)
	}
	saved, err := readSaved(env.Home)
	if errors.Is(err, os.ErrNotExist) {
		return "", cliutil.Usagef("no token: run `agentsmith mcp login %s` first (or use --token-file or %s)", o.url, envToken)
	}
	if err != nil {
		return "", err
	}
	if saved.URL != key(o.url) {
		return "", cliutil.Usagef("the saved token belongs to another dashboard; run `agentsmith mcp login %s`", o.url)
	}
	return checkToken(saved.Token)
}

func checkToken(tok string) (string, error) {
	if !strings.HasPrefix(tok, "ask_") || len(tok) < 32 || len(tok) > 128 || strings.ContainsAny(tok, " \t\r\n") {
		return "", cliutil.Usagef("that is not an Agent Smith API token (ask_…); create one under Settings → Connect an agent")
	}
	return tok, nil
}

// bridge relays newline-delimited JSON-RPC from stdin to POST /mcp and
// writes each answer as one line on stdout. It exits when stdin closes.
func bridge(args []string, env Env) error {
	o, err := parseArgs(args, true)
	if err != nil {
		return err
	}
	tok, err := resolveToken(o, env)
	if err != nil {
		return err
	}
	b := &relay{env: env, url: o.url.JoinPath("mcp").String(), dash: o.url.String(), token: tok,
		client: env.httpClient(o.url), log: logger(env.Stderr), out: bufio.NewWriter(env.Stdout)}
	return b.run(context.Background())
}

type relay struct {
	env        Env
	url, dash  string
	token      string
	client     *http.Client
	log        *slog.Logger
	out        *bufio.Writer
	negotiated string // the revision initialize settled on
}

// message is what the bridge reads from a client message to set headers.
type message struct {
	ID     *json.RawMessage `json:"id"`
	Method string           `json:"method"`
	Params struct {
		Name string `json:"name"`
		Meta struct {
			Version string `json:"io.modelcontextprotocol/protocolVersion"`
		} `json:"_meta"`
	} `json:"params"`
}

func (b *relay) run(ctx context.Context) error {
	r := bufio.NewReaderSize(b.env.Stdin, maxLine+1)
	for {
		line, err := readLine(r)
		if len(bytes.TrimSpace(line)) > 0 {
			b.handle(ctx, bytes.TrimSpace(line))
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			b.log.Warn("mcp bridge: line skipped", "reason", err.Error())
		}
	}
}

var errLineTooLong = errors.New("message over 64 KiB")

// readLine reads one line; an over-long line is consumed and refused.
func readLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > maxLine+1 {
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = r.ReadSlice('\n')
			}
			if errors.Is(err, io.EOF) {
				return nil, io.EOF
			}
			return nil, errLineTooLong
		}
		buf = append(buf, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}

func (b *relay) handle(ctx context.Context, line []byte) {
	var m message
	if json.Unmarshal(line, &m) != nil || m.Method == "" {
		// Not a request or notification (a client's response, a batch or
		// garbage): this bridge has nothing to relay it to.
		b.log.Warn("mcp bridge: message ignored", "reason", "not a JSON-RPC request or notification")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(line))
	if err != nil {
		b.fail(m, "cannot build the request")
		return
	}
	h := req.Header
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json, text/event-stream")
	h.Set("Authorization", "Bearer "+b.token)
	h.Set("Mcp-Method", m.Method)
	if m.Method == "tools/call" && m.Params.Name != "" {
		h.Set("Mcp-Name", m.Params.Name)
	}
	switch {
	case m.Params.Meta.Version != "":
		h.Set("MCP-Protocol-Version", m.Params.Meta.Version)
	case m.Method != "initialize" && b.negotiated != "":
		h.Set("MCP-Protocol-Version", b.negotiated)
	}
	start := time.Now()
	resp, err := b.client.Do(req)
	if err != nil {
		b.log.Warn("mcp bridge: dashboard unreachable", "method", m.Method, "err", err.Error())
		b.fail(m, "the dashboard did not answer; check the address and that it is running")
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		b.fail(m, "the dashboard's answer was unreadable or too large")
		return
	}
	b.log.Info("mcp bridge", "method", m.Method, "status", resp.StatusCode, "dur_ms", time.Since(start).Milliseconds())
	if resp.StatusCode == http.StatusAccepted {
		return // a notification: no output
	}
	if m.Method == "initialize" && resp.StatusCode == http.StatusOK {
		var r struct {
			Result struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"result"`
		}
		if json.Unmarshal(body, &r) == nil && r.Result.ProtocolVersion != "" && len(r.Result.ProtocolVersion) <= 32 {
			b.negotiated = r.Result.ProtocolVersion
		}
	}
	// The status first: an HTTP-level refusal (401, 429, 403, 5xx) carries
	// a JSON-RPC error with id null, which would leave the client's request
	// unanswered. Those become an error with the request's own id.
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		b.fail(m, "Token expired or revoked; run `agentsmith mcp login "+b.dash+"`")
		return
	case http.StatusTooManyRequests:
		retry := "a moment"
		if n, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && n > 0 && n < 86400 {
			retry = strconv.Itoa(n) + " s"
		}
		b.fail(m, "Rate limited; retry after "+retry)
		return
	}
	// Only a response to this request goes to the client: a JSON-RPC
	// response (result or error) whose id is the request's. A server-
	// initiated request, a notification or another id is dropped (this
	// server sends none; the bridge relays answers only).
	if m.ID != nil && isResponseTo(body, *m.ID) {
		b.write(body)
		return
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		b.log.Warn("mcp bridge: dashboard answer dropped", "method", m.Method, "reason", "not a response to this request")
		b.fail(m, "the dashboard's answer did not match this request")
		return
	}
	b.fail(m, fmt.Sprintf("the dashboard answered HTTP %d", resp.StatusCode))
}

// isResponseTo reports whether body is one JSON-RPC response (a result or
// an error, no method) whose id equals id.
func isResponseTo(body []byte, id json.RawMessage) bool {
	var v struct {
		JSONRPC string           `json:"jsonrpc"`
		ID      *json.RawMessage `json:"id"`
		Method  *string          `json:"method"`
		Result  json.RawMessage  `json:"result"`
		Error   json.RawMessage  `json:"error"`
	}
	t := bytes.TrimSpace(body)
	if len(t) == 0 || t[0] != '{' || json.Unmarshal(t, &v) != nil || v.JSONRPC != "2.0" || v.Method != nil || v.ID == nil {
		return false
	}
	if v.Result == nil && v.Error == nil {
		return false
	}
	var a, b bytes.Buffer
	if json.Compact(&a, *v.ID) != nil || json.Compact(&b, id) != nil {
		return false
	}
	return bytes.Equal(a.Bytes(), b.Bytes())
}

// write puts one message on stdout as a single line.
func (b *relay) write(body []byte) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, body); err != nil {
		return
	}
	buf.WriteByte('\n')
	_, _ = b.out.Write(buf.Bytes())
	_ = b.out.Flush()
}

// fail answers a request with a JSON-RPC error; a notification gets nothing.
func (b *relay) fail(m message, msg string) {
	if m.ID == nil {
		b.log.Warn("mcp bridge: notification failed", "method", m.Method, "reason", msg)
		return
	}
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID,
		"error": map[string]any{"code": -32603, "message": "agentsmith mcp: " + msg}})
	b.write(out)
}
