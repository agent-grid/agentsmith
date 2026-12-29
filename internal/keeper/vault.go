package keeper

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// vaultKeyRE is one version of one key, so nobody can swap the key behind it.
var vaultKeyRE = regexp.MustCompile(`^https://[a-z0-9-]{3,24}\.vault\.azure\.net/keys/[0-9A-Za-z-]{1,127}/[0-9a-f]{32}$`)

const vaultVersion = "2025-07-01"

// vault signs with the App's key, which only the vault holds.
type vault struct {
	keyID string
	token func(ctx context.Context, refused string) (string, error)
	http  *http.Client
	base  string // tests only: in place of the vault's host
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// envProxy is a variable for the test only.
var envProxy = http.ProxyFromEnvironment

// newHTTP is for every request of the keeper. Each goes out once, on a
// connection of its own: HTTP/2 and a kept connection can send one again by
// themselves. Without TLS no proxy is asked, since it would see the token.
func newHTTP(timeout time.Duration) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableKeepAlives = true
	t.ForceAttemptHTTP2 = false
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if t.TLSClientConfig != nil {
		t.TLSClientConfig.NextProtos = nil
	}
	t.Proxy = func(r *http.Request) (*url.URL, error) {
		if r.URL.Scheme != "https" {
			return nil, nil
		}
		return envProxy(r)
	}
	return &http.Client{Timeout: timeout, CheckRedirect: noRedirect, Transport: t}
}

// sign makes the RS256 signature of a SHA-256 digest. Its errors hold nothing
// of the request or the answer.
// https://learn.microsoft.com/en-us/rest/api/keyvault/keys/sign/sign
func (v *vault) sign(ctx context.Context, digest []byte) ([]byte, error) {
	body, err := json.Marshal(map[string]string{"alg": "RS256", "value": base64.RawURLEncoding.EncodeToString(digest)})
	if err != nil {
		return nil, err
	}
	address := v.keyID
	if v.base != "" {
		_, path, _ := strings.Cut(strings.TrimPrefix(address, "https://"), "/")
		address = v.base + "/" + path
	}
	used := ""
	for range 2 {
		if used, err = v.token(ctx, used); err != nil {
			return nil, errors.New("no sign-in for the vault")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, address+"/sign?api-version="+vaultVersion, bytes.NewReader(body))
		if err != nil {
			return nil, errors.New("no request for the vault")
		}
		req.Header.Set("Authorization", "Bearer "+used)
		req.Header.Set("Content-Type", "application/json")
		status, _, answer, err := fetch(v.http, req)
		if err != nil {
			return nil, errors.New("the vault did not answer")
		}
		if status == http.StatusUnauthorized {
			continue // signing changes nothing: once more with a new token
		}
		if status != http.StatusOK {
			return nil, statusError{"the vault", status}
		}
		var out struct {
			KeyID string `json:"kid"`
			Value string `json:"value"`
		}
		if decode(answer, &out) != nil || !strings.EqualFold(out.KeyID, v.keyID) {
			return nil, errors.New("the vault gave no signature of the key")
		}
		signature, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(out.Value, "="))
		if err != nil || len(signature) < 256 {
			return nil, errors.New("the vault gave no signature of the key")
		}
		return signature, nil
	}
	return nil, statusError{"the vault", http.StatusUnauthorized}
}

// maxAnswer bounds every answer the keeper reads.
const maxAnswer = 8 << 20

// fetch sends req and reads its whole answer. Its error is not to be shown: it
// can hold the address. With an error the status is 0, or that of an answer
// that was cut off.
func fetch(client *http.Client, req *http.Request) (int, http.Header, []byte, error) {
	req.Header.Set("User-Agent", "agentsmith")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err == nil && len(body) > maxAnswer {
		err = errors.New("too big")
	}
	return resp.StatusCode, resp.Header, body, err
}

// decode reads an answer in which no field is there twice: encoding/json would
// take the last one, in whatever case.
func decode(answer []byte, dst any) error {
	if !json.Valid(answer) { // it also bounds how deep the answer goes
		return errors.New("no JSON")
	}
	if err := plainKeys(json.NewDecoder(bytes.NewReader(answer)), func(string) bool { return true }); err != nil {
		return err
	}
	return json.Unmarshal(answer, dst)
}
