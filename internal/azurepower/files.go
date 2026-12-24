package azurepower

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"os"
	"path/filepath"
	"time"
)

const (
	// maxFile bounds both files. A certificate with its chain is far smaller.
	maxFile = 64 << 10
	// minKeyBits is the shortest RSA key Entra takes for a certificate.
	minKeyBits = 2048
)

// certificate is what is kept of the certificate file.
type certificate struct {
	thumbprint          string // x5t#S256: SHA-256 of the DER form, base64url
	notBefore, notAfter time.Time
	public              *rsa.PublicKey
}

// loadCert reads the first certificate of a PEM file. reason is "" or why
// not, in fixed words.
func loadCert(path string) (certificate, string) {
	if path == "" {
		return certificate{}, "not set"
	}
	// nonBlock: a pipe must not hang.
	f, err := os.OpenFile(path, os.O_RDONLY|nonBlock, 0)
	if err != nil {
		return certificate{}, "can't be opened"
	}
	defer f.Close()
	data, reason := readRegular(f)
	if reason != "" {
		return certificate{}, reason
	}
	for {
		var block *pem.Block
		if block, data = pem.Decode(data); block == nil {
			return certificate{}, "holds no PEM certificate"
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return certificate{}, "holds no PEM certificate"
		}
		public, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok || public.N.BitLen() < minKeyBits {
			return certificate{}, "needs an RSA key of 2048 bits or more"
		}
		sum := sha256.Sum256(cert.Raw)
		return certificate{base64.RawURLEncoding.EncodeToString(sum[:]), cert.NotBefore, cert.NotAfter, public}, ""
	}
}

// loadKey reads the private key that belongs to cert, from a file that only
// the user this process runs as can read or replace (openKey, per system). It
// returns the signing function, never the key.
func loadKey(path string, cert certificate) (func([]byte) ([]byte, error), string) {
	if path == "" {
		return nil, "not set"
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "can't be opened"
	}
	f, reason := openKey(abs)
	if reason != "" {
		return nil, reason
	}
	defer f.Close()
	data, reason := readRegular(f)
	if reason != "" {
		return nil, reason
	}
	key := parseKey(data)
	if key == nil {
		return nil, "holds no unencrypted RSA private key in PEM"
	}
	if key.Validate() != nil || !key.PublicKey.Equal(cert.public) {
		return nil, "does not match cert_file"
	}
	return func(digest []byte) ([]byte, error) {
		return rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest,
			&rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: crypto.SHA256})
	}, ""
}

// parseKey is the first RSA private key of a PEM file, nil without one.
func parseKey(data []byte) *rsa.PrivateKey {
	for {
		var block *pem.Block
		if block, data = pem.Decode(data); block == nil {
			return nil
		}
		switch block.Type {
		case "PRIVATE KEY":
			parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			if key, ok := parsed.(*rsa.PrivateKey); err == nil && ok {
				return key
			}
			return nil
		case "RSA PRIVATE KEY":
			if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
				return key
			}
			return nil
		}
	}
}

// readRegular reads a whole, small, regular file.
func readRegular(f *os.File) ([]byte, string) {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, "is not a regular file"
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, "can't be read"
	}
	if len(data) > maxFile {
		return nil, "is too big"
	}
	return data, ""
}
