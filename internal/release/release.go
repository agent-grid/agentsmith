// Package release signs and checks the signature of a release.
//
// A release is a set of files and a checksums.txt that names every one of them.
// checksums.txt.sig ties that list to one version and one commit:
//
//	agentsmith release signature v1
//	version v0.2.0
//	commit 0123456789abcdef0123456789abcdef01234567
//	checksums <SHA-256 of checksums.txt>
//	signature <Ed25519 over the four lines above, base64>
//
// The version is inside, so an older release that is also signed can't be
// passed off as a newer one. Whoever installs must still compare versions.
package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// SignatureFile is the name of the signature next to checksums.txt.
const SignatureFile = "checksums.txt.sig"

// Keys are public keys a release may be signed with, in base64. One, or two
// while the key is being changed: the old and the new one. Without any, no
// signature is good.
type Keys []string

// keys are the ones of this program. Nothing outside this package can change
// them.
var keys = Keys{}

var (
	// ErrNoKey says that this build knows no key, so it can't check anything.
	ErrNoKey = errors.New("this build knows no release key")
	// ErrSignature says that the signature is not one of ours for these files.
	ErrSignature = errors.New("the release signature is not good")

	versionText = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(-[0-9A-Za-z.-]{1,64})?$`)
	commitText  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sumText     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// signed is the text that the signature covers.
func signed(version, commit, sum string) (string, error) {
	if !versionText.MatchString(version) {
		return "", errors.New("that is not a release version")
	}
	if !commitText.MatchString(commit) {
		return "", errors.New("that is not a full commit SHA")
	}
	if !sumText.MatchString(sum) {
		return "", errors.New("that is not a SHA-256")
	}
	return fmt.Sprintf("agentsmith release signature v1\nversion %s\ncommit %s\nchecksums %s\n", version, commit, sum), nil
}

// Sign returns the contents of the signature file. sum is the SHA-256 of
// checksums.txt in hex. It refuses a key that Verify would not accept, so that
// no release goes out that nobody can check.
func Sign(private ed25519.PrivateKey, version, commit, sum string) ([]byte, error) {
	return keys.Sign(private, version, commit, sum)
}

// Sign is the package's Sign with these keys.
func (k Keys) Sign(private ed25519.PrivateKey, version, commit, sum string) ([]byte, error) {
	text, err := signed(version, commit, sum)
	if err != nil {
		return nil, err
	}
	if len(private) != ed25519.PrivateKeySize {
		return nil, errors.New("that is not a release key")
	}
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(private, []byte(text)))
	file := []byte(text + "signature " + signature + "\n")
	if _, err := k.verify(file, sum, version); err != nil {
		return nil, err
	}
	return file, nil
}

// Verify checks that file is our signature for this checksums.txt and exactly
// this version, and returns the commit that was released. The caller still has
// to compare each file with its line in checksums.txt.
func Verify(file, checksums []byte, version string) (commit string, err error) {
	return keys.Verify(file, checksums, version)
}

// Verify is the package's Verify with these keys.
func (k Keys) Verify(file, checksums []byte, version string) (commit string, err error) {
	sum := sha256.Sum256(checksums)
	return k.verify(file, hex.EncodeToString(sum[:]), version)
}

func (k Keys) verify(file []byte, sum, version string) (commit string, err error) {
	known, err := k.public()
	if err != nil {
		return "", err
	}
	// Only what signed() itself writes is accepted: nothing more, in no other
	// order, and no second spelling.
	lines := strings.Split(string(file), "\n")
	if len(lines) != 6 || lines[5] != "" {
		return "", ErrSignature
	}
	commit, isCommit := strings.CutPrefix(lines[2], "commit ")
	encoded, isSignature := strings.CutPrefix(lines[4], "signature ")
	if !isCommit || !isSignature {
		return "", ErrSignature
	}
	text, err := signed(version, commit, sum)
	if err != nil || text != strings.Join(lines[:4], "\n")+"\n" {
		return "", ErrSignature
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || base64.StdEncoding.EncodeToString(signature) != encoded {
		return "", ErrSignature
	}
	good := func(key ed25519.PublicKey) bool { return ed25519.Verify(key, []byte(text), signature) }
	if !slices.ContainsFunc(known, good) {
		return "", ErrSignature
	}
	return commit, nil
}

// public decodes the keys. One that is broken breaks them all: it is a mistake
// in the source, and a test finds it.
func (keys Keys) public() ([]ed25519.PublicKey, error) {
	if len(keys) == 0 {
		return nil, ErrNoKey
	}
	if len(keys) > 2 {
		return nil, errors.New("this build has more than two release keys")
	}
	var found []ed25519.PublicKey
	for _, text := range keys {
		key, err := base64.StdEncoding.Strict().DecodeString(text)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return nil, errors.New("this build has a broken release key")
		}
		found = append(found, key)
	}
	return found, nil
}
