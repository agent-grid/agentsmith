package github

import (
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
	"time"
)

// ParseAppKey reads a GitHub App's private key: the PEM file GitHub gives
// (PKCS #1), or the same key as PKCS #8. Errors say nothing of the content.
func ParseAppKey(raw []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("not a PEM file")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		other, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("not an unencrypted RSA private key")
		}
		var ok bool
		if key, ok = other.(*rsa.PrivateKey); !ok {
			return nil, errors.New("not an RSA key")
		}
	}
	if key.N.BitLen() < 2048 {
		return nil, errors.New("the RSA key is shorter than 2048 bits")
	}
	return key, nil
}

// AppJWT signs the short-lived JWT (RS256) a GitHub App authenticates with.
// issuer is the App ID or its Client ID.
func AppJWT(key *rsa.PrivateKey, issuer string, now time.Time) (string, error) {
	// GitHub refuses one issued in its future or valid for over 10 minutes:
	// allow for a clock that is off by up to a minute.
	claims, err := json.Marshal(struct {
		IssuedAt  int64  `json:"iat"`
		ExpiresAt int64  `json:"exp"`
		Issuer    string `json:"iss"`
	}{now.Add(-time.Minute).Unix(), now.Add(9 * time.Minute).Unix(), issuer})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signed := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("could not sign with the App's key")
	}
	return signed + "." + enc.EncodeToString(sig), nil
}

// InstallationToken is a token that acts as the App on one installation. Its
// JSON is what the dashboard's token source reads (SPEC.md §4.1.1).
type InstallationToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// CreateInstallationToken makes a token for one installation; GitHub lets it
// live one hour. c is authenticated with the App's JWT.
func (c *Client) CreateInstallationToken(ctx context.Context, installationID int64) (InstallationToken, error) {
	var out InstallationToken
	if installationID <= 0 {
		return out, errors.New("invalid installation id")
	}
	_, err := c.request(ctx, "POST", c.path(fmt.Sprintf("/app/installations/%d/access_tokens", installationID), ""), &out)
	if err == nil && (out.Token == "" || out.ExpiresAt.IsZero()) {
		err = ErrDecode
	}
	return out, err
}
