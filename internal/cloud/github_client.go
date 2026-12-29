package cloud

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const ghAPI = "https://api.github.com"
const ghOAuth = "https://github.com/login/oauth"
const ghCallback = "/connect/github/callback"
const ghMaxID = 1<<53 - 1

type ghError struct {
	code  string
	retry int64
}

func (e ghError) Error() string { return e.code }

func ghReason(err error) ghError {
	var e ghError
	if errors.As(err, &e) {
		return e
	}
	return ghError{code: "github_unavailable"}
}

var (
	ghDenied      = ghError{code: "permission_denied"}
	ghReauth      = ghError{code: "reauth_required"}
	ghUnavailable = ghError{code: "github_unavailable"}
	ghMissing     = ghError{code: "installation_unavailable"}
	ghAdmin       = ghError{code: "admin_required"}
	ghSelected    = ghError{code: "selected_required"}
	ghName        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9_.-]+$`)
	ghCode        = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	ghSlug        = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	ghNext        = regexp.MustCompile(`;\s*rel="next"`)
)

// Endpoints and pagination are constructed locally. Never follow a response
// URL, forward credentials on redirect, or propagate provider errors/bodies.
func (s *Server) ghCall(ctx context.Context, token, path string, body any, out any) (bool, error) {
	endpoint := ghAPI + path
	method := http.MethodGet
	var reader io.Reader
	content := "application/json"
	if body != nil {
		method = http.MethodPost
		if form, ok := body.(url.Values); ok {
			content = "application/x-www-form-urlencoded"
			reader = strings.NewReader(form.Encode())
			endpoint = ghOAuth + "/access_token"
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				return false, ghUnavailable
			}
			reader = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return false, ghUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Agent-Smith-Cloud")
	if body != nil {
		req.Header.Set("Content-Type", content)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	client := *s.Client
	client.Jar = nil
	if client.Timeout <= 0 || client.Timeout > 15*time.Second {
		client.Timeout = 15 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	budget, _ := ctx.Value(ghBudgetKey{}).(*ghBudget)
	if budget != nil {
		if err := budget.spend(ctx, s); err != nil {
			return false, err
		}
	}
	res, err := client.Do(req)
	if err != nil {
		return false, ghUnavailable
	}
	defer res.Body.Close()
	h := res.Header
	if h.Get("X-GitHub-SSO") != "" {
		return false, ghError{code: "saml_required"}
	}
	switch res.StatusCode {
	case 200, 201:
		if budget != nil {
			left, parseErr := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
			if parseErr == nil && left <= 1000 {
				reset, _ := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
				budget.pause = max(reset, s.Now().Unix()+60)
			}
		}
	case 401:
		return false, ghReauth
	case 403, 429:
		wait := h.Get("Retry-After")
		exhausted := h.Get("X-RateLimit-Remaining") == "0"
		if res.StatusCode == 403 && wait == "" && !exhausted {
			var reason struct{ Message string }
			_ = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&reason)
			if !strings.Contains(strings.ToLower(reason.Message), "rate limit") {
				return false, ghDenied
			}
		}
		now := s.Now().Unix()
		var until int64
		if v, e := strconv.ParseInt(wait, 10, 32); e == nil && v > 0 {
			until = now + v
		} else if t, e := http.ParseTime(wait); e == nil {
			until = t.Unix()
		}
		if exhausted {
			if reset, e := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); e == nil {
				until = max(until, reset)
			}
		}
		return false, ghError{"rate_limited", max(now+60, until)}
	case 404, 410:
		return false, ghMissing
	default:
		return false, ghUnavailable
	}
	const maxReply = 32 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, maxReply+1))
	if err != nil || len(b) > maxReply || json.Unmarshal(b, out) != nil {
		return false, ghUnavailable
	}
	return ghNext.MatchString(h.Get("Link")), nil
}

func ghPages[T any](ctx context.Context, s *Server, token, path string, visit func(T) error) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for page := 1; ; page++ {
		var result T
		more, err := s.ghCall(ctx, token, fmt.Sprintf("%s%sper_page=100&page=%d", path, sep, page), nil, &result)
		if err != nil {
			return err
		}
		if err = visit(result); err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}

type ghToken struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	TTL     int64  `json:"expires_in"`
	Error   string `json:"error"`
	Expires int64  `json:"expires"`
}

func (s *Server) ghExchange(ctx context.Context, form url.Values) (ghToken, error) {
	form.Set("client_id", s.Config.AppClientID)
	form.Set("client_secret", s.Config.AppClientSecret)
	var t ghToken
	if _, err := s.ghCall(ctx, "", "", form, &t); err != nil {
		return ghToken{}, err
	}
	if t.Error != "" || t.Access == "" || t.TTL <= 0 || t.Refresh == "" {
		return ghToken{}, ghReauth
	}
	t.Expires = s.Now().Unix() + t.TTL
	return t, nil
}

type ghAccount struct {
	ID    int64
	Type  string
	Login string
}

type ghInstallation struct {
	ID          int64
	AppID       int64 `json:"app_id"`
	Account     ghAccount
	TargetID    int64      `json:"target_id"`
	TargetType  string     `json:"target_type"`
	Suspended   *time.Time `json:"suspended_at"`
	Selection   string     `json:"repository_selection"`
	Permissions map[string]string
}

func ghReadOnly(p map[string]string) bool {
	return len(p) == 2 && p["actions"] == "read" && p["metadata"] == "read"
}

type ghRepo struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

type ghIdentity struct {
	user, account int64
	kind          string
	repos         map[int64]string
}

func (s *Server) ghVerify(ctx context.Context, token string, install int64, owner bool) (ghIdentity, error) {
	var who ghAccount
	var proof ghIdentity
	if _, err := s.ghCall(ctx, token, "/user", nil, &who); err != nil {
		return proof, err
	}
	if who.ID <= 0 || who.Type != "User" {
		return proof, ghDenied
	}
	proof.user = who.ID
	var found ghInstallation
	type installs struct{ Installations []ghInstallation }
	err := ghPages(ctx, s, token, "/user/installations", func(p installs) error {
		if p.Installations == nil {
			return ghUnavailable
		}
		for _, i := range p.Installations {
			if i.ID == install {
				found = i
			}
		}
		return nil
	})
	if err != nil {
		return proof, err
	}
	a := found.Account
	if install <= 0 || found.ID != install || found.Suspended != nil {
		return proof, ghMissing
	}
	if strconv.FormatInt(found.AppID, 10) != s.Config.AppID || a.ID <= 0 || a.ID != found.TargetID || a.Type != found.TargetType ||
		(a.Type != "Organization" && a.Type != "User") || !ghReadOnly(found.Permissions) {
		return proof, ghDenied
	}
	if found.Selection != "selected" {
		return proof, ghSelected
	}
	proof.account, proof.kind = a.ID, a.Type
	if owner {
		if a.Type == "User" && a.ID != who.ID {
			return proof, ghAdmin
		}
		if a.Type == "Organization" {
			var admin bool
			type membership struct {
				State, Role  string
				Organization ghAccount
			}
			err = ghPages(ctx, s, token, "/user/memberships/orgs?state=active", func(p []membership) error {
				for _, m := range p {
					if m.State == "active" && m.Role == "admin" && m.Organization.ID == a.ID {
						admin = true
					}
				}
				return nil
			})
			if err != nil {
				return proof, err
			}
			if !admin {
				return proof, ghAdmin
			}
		}
	}
	proof.repos = map[int64]string{}
	type repoList struct {
		Repositories []struct {
			ID          int64
			FullName    string `json:"full_name"`
			Owner       ghAccount
			Permissions struct{ Pull bool }
		}
	}
	path := fmt.Sprintf("/user/installations/%d/repositories", install)
	err = ghPages(ctx, s, token, path, func(p repoList) error {
		if p.Repositories == nil {
			return ghUnavailable
		}
		for _, r := range p.Repositories {
			name, base, _ := strings.Cut(r.FullName, "/")
			if r.ID <= 0 || r.ID > ghMaxID || r.Owner.ID != a.ID || !strings.EqualFold(name, a.Login) || !ghName.MatchString(r.FullName) || base == "." || base == ".." {
				return ghDenied
			}
			if r.Permissions.Pull {
				proof.repos[r.ID] = r.FullName
			}
		}
		return nil
	})
	return proof, err
}

func (s *Server) ghJWT() (string, error) {
	block, _ := pem.Decode([]byte(s.Config.AppPrivateKey))
	if block == nil {
		return "", ghUnavailable
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		v, e := x509.ParsePKCS8PrivateKey(block.Bytes)
		var ok bool
		if key, ok = v.(*rsa.PrivateKey); e != nil || !ok {
			return "", ghUnavailable
		}
	}
	if key.N.BitLen() < 2048 {
		return "", ghUnavailable
	}
	now := s.Now().Unix()
	claims, _ := json.Marshal(map[string]any{"iss": s.Config.AppClientID, "iat": now - 60, "exp": now + 480})
	encode := base64.RawURLEncoding.EncodeToString
	payload := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	hash := sha256.Sum256([]byte(payload))
	signed, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
	if err != nil {
		return "", ghUnavailable
	}
	return payload + "." + encode(signed), nil
}

// Scope even the short-lived server credential to a single immutable repo ID.
// A rename or a name reused between authorization and polling cannot redirect it.
func (s *Server) ghRepoToken(ctx context.Context, install, repo int64) (string, error) {
	jwt, err := s.ghJWT()
	if err != nil {
		return "", err
	}
	var result struct {
		Token        string
		Permissions  map[string]string
		Repositories []struct{ ID int64 }
	}
	params := map[string]any{"repository_ids": []int64{repo}, "permissions": map[string]string{"actions": "read", "metadata": "read"}}
	_, err = s.ghCall(ctx, jwt, fmt.Sprintf("/app/installations/%d/access_tokens", install), params, &result)
	if err != nil {
		return "", err
	}
	if result.Token == "" || !ghReadOnly(result.Permissions) || len(result.Repositories) != 1 || result.Repositories[0].ID != repo {
		return "", ghDenied
	}
	return result.Token, nil
}
