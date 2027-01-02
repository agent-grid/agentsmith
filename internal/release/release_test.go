package release

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

const (
	testVersion = "v0.2.0"
	testCommit  = "0123456789abcdef0123456789abcdef01234567"
)

var testSums = []byte("aa  agentsmith-linux-amd64\n")

// testSum is what sha256sum says about testSums.
const testSum = "01d6fd44538e64a0f2d2640925303bf1f7fc513eb072d9b95c71456a4d4911f9"

// testKey is made from a fixed seed: no secret, and never one of our keys.
func testKey(n byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{n}, ed25519.SeedSize))
}

func public(key ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
}

func setKeys(t *testing.T, to ...string) {
	t.Helper()
	before := keys
	keys = to
	t.Cleanup(func() { keys = before })
}

func sign(t *testing.T, key ed25519.PrivateKey) []byte {
	t.Helper()
	file, err := Sign(key, testVersion, testCommit, testSum)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// The keys in the source must be readable, or no server could check a release.
func TestKeysInThisBuild(t *testing.T) {
	if _, err := keys.public(); err != nil && !errors.Is(err, ErrNoKey) {
		t.Fatal(err)
	}
	for _, n := range []byte{1, 2, 3} {
		for _, key := range keys {
			if key == public(testKey(n)) {
				t.Fatal("a key of the tests is a release key")
			}
		}
	}
}

func TestSignAndVerify(t *testing.T) {
	setKeys(t, public(testKey(1)))
	file := sign(t, testKey(1))
	// The format is a contract with servers that are already installed.
	want := "agentsmith release signature v1\nversion v0.2.0\ncommit " + testCommit + "\nchecksums " + testSum + "\nsignature "
	if got := string(file); !strings.HasPrefix(got, want) || len(got) != len(want)+89 {
		t.Fatalf("the file is\n%s", got)
	}
	commit, err := Verify(file, testSums, testVersion)
	if err != nil || commit != testCommit {
		t.Fatalf("Verify = %q, %v", commit, err)
	}
}

// While the key changes, a release signed with either one is good.
func TestTwoKeys(t *testing.T) {
	setKeys(t, public(testKey(1)), public(testKey(2)))
	for _, n := range []byte{1, 2} {
		if _, err := Verify(sign(t, testKey(n)), testSums, testVersion); err != nil {
			t.Errorf("key %d: %v", n, err)
		}
	}
	old := sign(t, testKey(1))
	setKeys(t, public(testKey(2)))
	if _, err := Verify(old, testSums, testVersion); !errors.Is(err, ErrSignature) {
		t.Errorf("signed with the key that was taken out: %v", err)
	}
}

func TestVerifyRefuses(t *testing.T) {
	setKeys(t, public(testKey(1)))
	good := string(sign(t, testKey(1)))
	lines := strings.SplitAfter(good, "\n")
	replaced := func(old, with string) string {
		t.Helper()
		if !strings.Contains(good, old) {
			t.Fatalf("%q is not in the file", old)
		}
		return strings.Replace(good, old, with, 1)
	}
	// Another message, really signed with our key.
	otherText := strings.Replace(strings.Join(lines[:4], ""), "signature v1", "signature v2", 1)
	other := otherText + "signature " + base64.StdEncoding.EncodeToString(ed25519.Sign(testKey(1), []byte(otherText))) + "\n"

	signature := strings.TrimSuffix(strings.TrimPrefix(lines[4], "signature "), "\n")
	raw, _ := base64.StdEncoding.DecodeString(signature)
	// The last digit before the padding has bits that decoding ignores.
	digits := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	last := strings.IndexByte(digits, signature[85])
	respelled := signature[:85] + string(digits[last^1]) + "=="

	for name, file := range map[string]string{
		"empty":                     "",
		"text only":                 strings.Join(lines[:4], ""),
		"no signature":              strings.Join(lines[:4], "") + "signature \n",
		"short signature":           replaced(signature, base64.StdEncoding.EncodeToString(raw[:63])),
		"long signature":            replaced(signature, base64.StdEncoding.EncodeToString(append(raw, 0))),
		"respelled signature":       replaced(signature, respelled),
		"another version":           replaced("v0.2.0", "v0.2.1"),
		"another commit":            replaced("commit 0", "commit 1"),
		"capitals":                  replaced("abcdef", "ABCDEF"),
		"another format":            other,
		"no last newline":           strings.TrimSuffix(good, "\n"),
		"one newline more":          good + "\n",
		"a line more":               good + "x y\n",
		"Windows line ends":         strings.ReplaceAll(good, "\n", "\r\n"),
		"a return in the signature": replaced("==\n", "==\r\n"),
		"a return in its middle":    replaced(signature, signature[:40]+"\r"+signature[40:]),
		"lines swapped":             lines[0] + lines[2] + lines[1] + lines[3] + lines[4],
		"a space more":              replaced("version ", "version  "),
		"signed by nobody":          string(unsafeSign(testKey(3))),
		"a line break in text":      replaced("commit ", "commit \n"),
	} {
		if commit, err := Verify([]byte(file), testSums, testVersion); !errors.Is(err, ErrSignature) || commit != "" {
			t.Errorf("%s: %q, %v", name, commit, err)
		}
	}
	if _, err := Verify([]byte(good), append(testSums, '\n'), testVersion); !errors.Is(err, ErrSignature) {
		t.Errorf("other checksums: %v", err)
	}
	// An older release that we did sign, offered as another version.
	for _, version := range []string{"v0.2.1", "0.2.0", "", "v0.2.0\n"} {
		if _, err := Verify([]byte(good), testSums, version); !errors.Is(err, ErrSignature) {
			t.Errorf("as version %q: %v", version, err)
		}
	}
}

// unsafeSign signs without the check that Sign makes.
func unsafeSign(key ed25519.PrivateKey) []byte {
	text, _ := signed(testVersion, testCommit, testSum)
	return []byte(text + "signature " + base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte(text))) + "\n")
}

func TestKeyList(t *testing.T) {
	one := public(testKey(1))
	file := unsafeSign(testKey(1))
	setKeys(t)
	if _, err := Verify(file, testSums, testVersion); !errors.Is(err, ErrNoKey) {
		t.Errorf("no key: %v", err)
	}
	for name, list := range map[string][]string{
		"three":         {one, public(testKey(2)), public(testKey(3))},
		"one is broken": {one, "AAAA"},
		"no base64":     {"?"},
		"an empty one":  {one, ""},
	} {
		setKeys(t, list...)
		if _, err := Verify(file, testSums, testVersion); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSignRefuses(t *testing.T) {
	setKeys(t, public(testKey(1)))
	for name, try := range map[string]func() ([]byte, error){
		"a key nobody knows": func() ([]byte, error) { return Sign(testKey(2), testVersion, testCommit, testSum) },
		"half a key":         func() ([]byte, error) { return Sign(testKey(1)[:32], testVersion, testCommit, testSum) },
		"no key":             func() ([]byte, error) { return Sign(nil, testVersion, testCommit, testSum) },
		"a short commit":     func() ([]byte, error) { return Sign(testKey(1), testVersion, testCommit[:12], testSum) },
		"a snapshot":         func() ([]byte, error) { return Sign(testKey(1), "v0.2", testCommit, testSum) },
		"no sum":             func() ([]byte, error) { return Sign(testKey(1), testVersion, testCommit, "") },
		"a line break":       func() ([]byte, error) { return Sign(testKey(1), "v0.2.0\nx", testCommit, testSum) },
	} {
		if file, err := try(); err == nil || file != nil {
			t.Errorf("%s: signed", name)
		}
	}
}
