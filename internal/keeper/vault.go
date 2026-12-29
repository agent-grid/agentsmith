package keeper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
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

func newHTTP(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: noRedirect}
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
		if json.Unmarshal(answer, &out) != nil || !strings.EqualFold(out.KeyID, v.keyID) {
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
// can hold the address.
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
