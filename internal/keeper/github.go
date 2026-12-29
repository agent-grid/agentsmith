package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// internal/github can also register and delete runners. The keeper must not be
// able to, so it has a client of its own with the four requests below.

type op int

const (
	opToken op = iota
	opList
	opRead
	opLabels
)

type call struct{ method, path string }

// calls is every request GitHub can get from the keeper. TestCalls holds the
// same list: a new entry is a decision.
// https://docs.github.com/en/rest/actions/self-hosted-runners
var calls = map[op]call{
	opToken:  {http.MethodPost, "/app/installations/%d/access_tokens"},
	opList:   {http.MethodGet, "/orgs/%s/actions/runners"},
	opRead:   {http.MethodGet, "/orgs/%s/actions/runners/%d"},
	opLabels: {http.MethodPut, "/orgs/%s/actions/runners/%d/labels"},
}

const githubURL = "https://api.github.com"

// statusError is an answer that is not a success, without what it said.
type statusError struct {
	who    string
	status int
}

func (e statusError) Error() string { return fmt.Sprintf("%s answered HTTP %d", e.who, e.status) }

var errGitHub = errors.New("GitHub gave no usable answer")

type labelClient struct {
	base, org string
	app       string
	install   int64
	write     bool // ask for a token that may write
	sign      func(ctx context.Context, digest []byte) ([]byte, error)
	http      *http.Client
	now       func() time.Time

	token   string
	renewAt time.Time
	waitFor time.Time // GitHub asked for a pause
}

// permission is the only right a token is asked for.
func (c *labelClient) permission() string {
	if c.write {
		return "write"
	}
	return "read"
}

// bearer is the installation token. It lives for an hour, in memory only.
func (c *labelClient) bearer(ctx context.Context) (string, error) {
	now := c.now()
	if c.token != "" && now.Before(c.renewAt) {
		return c.token, nil
	}
	c.token = ""
	claims, err := json.Marshal(struct {
		IssuedAt  int64  `json:"iat"`
		ExpiresAt int64  `json:"exp"`
		Issuer    string `json:"iss"`
	}{now.Add(-time.Minute).Unix(), now.Add(9 * time.Minute).Unix(), c.app})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	signed := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	digest := sha256.Sum256([]byte(signed))
	signature, err := c.sign(ctx, digest[:])
	if err != nil {
		return "", err
	}
	var out struct {
		Token       string            `json:"token"`
		ExpiresAt   time.Time         `json:"expires_at"`
		Permissions map[string]string `json:"permissions"`
	}
	ask := map[string]any{"permissions": map[string]string{"organization_self_hosted_runners": c.permission()}}
	if err := c.send(ctx, opToken, signed+"."+encode(signature), "", ask, &out, c.install); err != nil {
		return "", err
	}
	life := min(out.ExpiresAt.Sub(now), 61*time.Minute)
	if !strings.HasPrefix(out.Token, "ghs_") || len(out.Token) < 12 || len(out.Token) > 4096 || life < time.Minute {
		return "", errGitHub
	}
	if out.Permissions["organization_self_hosted_runners"] != c.permission() {
		return "", errors.New("the App has no such right on self-hosted runners")
	}
	c.token, c.renewAt = out.Token, now.Add(life-min(5*time.Minute, life/2))
	return c.token, nil
}

// do is one request with the installation token. A 401 drops the token, so the
// next round has a new one: nothing is sent twice here.
func (c *labelClient) do(ctx context.Context, o op, query string, body, dst any, args ...any) error {
	bearer, err := c.bearer(ctx)
	if err != nil {
		return err
	}
	err = c.send(ctx, o, bearer, query, body, dst, args...)
	var status statusError
	if errors.As(err, &status) && status.status == http.StatusUnauthorized {
		c.token = ""
	}
	return err
}

// send is the only place that builds a request for GitHub.
func (c *labelClient) send(ctx context.Context, o op, bearer, query string, body, dst any, args ...any) error {
	if c.now().Before(c.waitFor) {
		return errors.New("GitHub asked for a pause")
	}
	k, known := calls[o]
	if !known {
		return errors.New("no such request")
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, k.method, c.base+fmt.Sprintf(k.path, args...)+query, bytes.NewReader(payload))
	if err != nil {
		return errors.New("no request for GitHub")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	status, header, answer, err := fetch(c.http, req)
	if err != nil {
		return errGitHub
	}
	if status == http.StatusForbidden || status == http.StatusTooManyRequests {
		c.pause(status, header)
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return statusError{"GitHub", status}
	}
	if json.Unmarshal(answer, dst) != nil {
		return errGitHub
	}
	return nil
}

// pause obeys a rate limit: at most an hour, a minute when GitHub names no time.
func (c *labelClient) pause(status int, header http.Header) {
	now := c.now()
	until := time.Time{}
	if s, err := strconv.Atoi(header.Get("Retry-After")); err == nil && s >= 0 {
		until = now.Add(time.Duration(min(s, 3600)) * time.Second)
	} else if header.Get("X-RateLimit-Remaining") == "0" {
		if unix, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			until = time.Unix(unix, 0)
		}
	} else if status == http.StatusTooManyRequests {
		until = now.Add(time.Minute)
	}
	if limit := now.Add(time.Hour); until.After(limit) {
		until = limit
	}
	c.waitFor = until
}

type ghLabels []struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type ghRunner struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	Labels ghLabels `json:"labels"`
}

// runner is what GitHub shows; ok is false when it left something out.
func (c *labelClient) runner(r ghRunner) (Runner, bool) {
	if r.ID <= 0 || r.Name == "" || r.Labels == nil {
		return Runner{}, false
	}
	out := Runner{GitHubID: r.ID, Name: r.Name, Scope: c.org, Labels: []string{}}
	for _, l := range r.Labels {
		if l.Name == "" {
			return Runner{}, false
		}
		out.Labels = append(out.Labels, l.Name)
		out.Fixed = out.Fixed || l.Type == "read-only"
	}
	return out, true
}

// list is every runner of the organization, or an error: never a part.
func (c *labelClient) list(ctx context.Context) (map[int64]Runner, error) {
	out := map[int64]Runner{}
	total := -1
	for page := 1; page <= 100; page++ {
		var body struct {
			Total   *int       `json:"total_count"`
			Runners []ghRunner `json:"runners"`
		}
		if err := c.do(ctx, opList, fmt.Sprintf("?per_page=100&page=%d", page), nil, &body, c.org); err != nil {
			return nil, err
		}
		if body.Total == nil || *body.Total < 0 || total >= 0 && *body.Total != total {
			return nil, errGitHub
		}
		total = *body.Total
		for _, r := range body.Runners {
			x, ok := c.runner(r)
			if _, twice := out[x.GitHubID]; !ok || twice {
				return nil, errGitHub
			}
			out[x.GitHubID] = x
		}
		if len(out) == total {
			return out, nil
		}
		if len(body.Runners) == 0 || len(out) > total {
			return nil, errGitHub
		}
	}
	return nil, errGitHub
}

func (c *labelClient) read(ctx context.Context, id int64) (Runner, error) {
	var body ghRunner
	if err := c.do(ctx, opRead, "", nil, &body, c.org, id); err != nil {
		return Runner{}, err
	}
	out, ok := c.runner(body)
	if !ok || out.GitHubID != id {
		return Runner{}, errGitHub
	}
	return out, nil
}

// set replaces the labels of one runner in one request. An error does not say
// that nothing happened: read before the next try.
func (c *labelClient) set(ctx context.Context, id int64, labels []string) error {
	var body struct {
		Labels ghLabels `json:"labels"`
	}
	if err := c.do(ctx, opLabels, "", map[string]any{"labels": labels}, &body, c.org, id); err != nil {
		return err
	}
	var got []string
	for _, l := range body.Labels {
		got = append(got, l.Name)
	}
	if !sameLabels(got, labels) {
		return errGitHub
	}
	return nil
}
