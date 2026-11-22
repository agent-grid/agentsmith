package server

// Sign-in for `server run --dev` (SPEC.md §8, "Development"). Being a
// loopback peer is not a credential: a same-host proxy or another local
// account is one too. So a dev server signs in only through a one-time link
// it prints at startup (and, with --dev-signin-file, writes to a 0600 file),
// like Jupyter. Dev sessions live in this process's memory only, so they
// end with it and are never valid on a production server using the same
// data dir.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// devMaxSessions caps the dev sessions alive at once.
	devMaxSessions = 16
	// devSignInPath is the one route that signs in without a password.
	devSignInPath = "/__dev/signin"
)

// errDevSessionsFull means the dev session cap is reached.
var errDevSessionsFull = errors.New("too many dev sessions")

// devHost reports whether a host is one of the literal loopback names --dev
// accepts: 127.0.0.1, ::1 or localhost. Other 127/8 addresses and
// IPv4-mapped forms (::ffff:127.0.0.1) are refused, so the sign-in link
// always names the address the server listens on.
func devHost(host string) bool {
	switch strings.ToLower(strings.Trim(host, "[]")) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

// devListenOK reports whether --dev may listen on addr.
func devListenOK(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && devHost(host)
}

// devPublicURLOK reports whether public_url points at this machine's
// loopback, so the Host check admits nothing a proxy could forward.
func devPublicURLOK(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && devHost(u.Hostname())
}

// newDevSignInToken returns 128 random bits, hex-encoded.
func newDevSignInToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// signInLink is the current one-time sign-in URL.
func (d *devUI) signInLink() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.signInBase + devSignInPath + "?t=" + d.token
}

// signIn spends the token for a new session with the given hash. The token
// rotates on success, and the sign-in file, if any, gets the new link.
func (d *devUI) signIn(token, sessionHash string, now time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(token) != len(d.token) || subtle.ConstantTimeCompare([]byte(token), []byte(d.token)) != 1 {
		return errors.New("bad token")
	}
	for h, exp := range d.sessions {
		if !now.Before(exp) {
			delete(d.sessions, h)
		}
	}
	if len(d.sessions) >= devMaxSessions {
		return errDevSessionsFull
	}
	next, err := newDevSignInToken()
	if err != nil {
		return err
	}
	d.token = next
	d.sessions[sessionHash] = now.Add(sessionTTL)
	if d.signInFile != "" {
		if err := writeSignInFile(d.signInFile, d.signInBase+devSignInPath+"?t="+next); err != nil {
			d.fileErr = err
		}
	}
	return nil
}

func (d *devUI) sessionValid(hash string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	exp, ok := d.sessions[hash]
	return ok && now.Before(exp)
}

func (d *devUI) endSession(hash string) {
	d.mu.Lock()
	delete(d.sessions, hash)
	d.mu.Unlock()
}

// writeSignInFile replaces path with a 0600 file holding the link: a
// private temporary file in the same directory, renamed over path, so a
// reader never sees half a link and a symlink at path is replaced, not
// followed.
func writeSignInFile(path, link string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".agentsmith-signin-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.WriteString(link + "\n")
	if err := f.Chmod(0o600); werr == nil {
		werr = err
	}
	if err := f.Close(); werr == nil {
		werr = err
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
	return werr
}

// PublishDevSignIn writes the current sign-in link to the sign-in file, if
// one was asked for, and returns the link. `server run` prints it once.
func (s *Server) PublishDevSignIn() (string, error) {
	if s.dev == nil {
		return "", nil
	}
	link := s.dev.signInLink()
	if s.dev.signInFile != "" {
		if err := writeSignInFile(s.dev.signInFile, link); err != nil {
			return "", err
		}
	}
	return link, nil
}

// devSignInDirect reports whether a sign-in request came straight from a
// browser on this machine: a loopback peer, a Host of literally 127.0.0.1,
// localhost or [::1] with the listen port, and no header a proxy adds.
func (s *Server) devSignInDirect(r *http.Request) bool {
	if !isLoopbackHost(clientIP(r)) {
		return false
	}
	for k := range r.Header {
		switch k = strings.ToLower(k); {
		case k == "forwarded", k == "via", k == "x-real-ip", strings.HasPrefix(k, "x-forwarded-"):
			return false
		}
	}
	_, ps, err := net.SplitHostPort(s.Cfg.Listen)
	if err != nil {
		return false
	}
	port := strconv.Itoa(numericPort(ps))
	host := strings.ToLower(r.Host)
	for _, name := range []string{"127.0.0.1", "localhost", "[::1]"} {
		if host == name+":"+port {
			return true
		}
	}
	return false
}

// handleDevSignIn: GET /__dev/signin?t=TOKEN (dev mode only). It spends the
// one-time token, sets a dev session and redirects to the dashboard.
func (s *Server) handleDevSignIn(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.devSignInDirect(r) {
		writeError(w, http.StatusForbidden, "forbidden",
			"open the sign-in link in a browser on this machine, at 127.0.0.1, localhost or [::1], not through a proxy")
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		s.internalError(w, r, err)
		return
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	switch err := s.dev.signIn(r.URL.Query().Get("t"), hashToken(id), s.Now()); {
	case errors.Is(err, errDevSessionsFull):
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many dev sessions; restart the dev server")
		return
	case err != nil:
		s.Log.Warn("dev sign-in refused", "ip", clientIP(r))
		writeError(w, http.StatusForbidden, "forbidden",
			"this sign-in link was used already or is from an earlier run; use the newest link the dev server printed")
		return
	}
	if err := s.dev.takeFileErr(); err != nil {
		s.Log.Error("could not write the new sign-in link to the sign-in file", "err", err)
	}
	http.SetCookie(w, &http.Cookie{
		Name: s.sessionCookieName(), Value: id, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
	s.Log.Info("dev: signed in with the one-time link", "ip", clientIP(r))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (d *devUI) takeFileErr() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	err := d.fileErr
	d.fileErr = nil
	return err
}
