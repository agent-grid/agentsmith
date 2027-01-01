// Command release-sign makes the release key, signs a release with it, and
// checks a signature. See packaging/README.md.
//
//	release-sign keygen                       the private half to standard output,
//	                                          which must be a pipe, and the
//	                                          public half to standard error
//	release-sign sign VERSION COMMIT SHA256   the signature for a checksums.txt
//	                                          with that SHA-256. Reads the key
//	                                          from RELEASE_SIGNING_KEY
//	release-sign verify DIR VERSION COMMIT    checks checksums.txt.sig in DIR
//
// The private half is never in an argument, a file or a message.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/agent-grid/agentsmith/internal/release"
)

const keyVariable = "RELEASE_SIGNING_KEY"

// verifySignature is replaced in tests, which have none of our keys.
var verifySignature = release.Verify

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr, isPipe(os.Stdout)); err != nil {
		fmt.Fprintln(os.Stderr, "release-sign:", err)
		os.Exit(1)
	}
}

func isPipe(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&fs.ModeNamedPipe != 0
}

func run(args []string, out, log io.Writer, toPipe bool) error {
	command := ""
	if len(args) > 0 {
		command = args[0]
	}
	switch {
	case command == "keygen" && len(args) == 1:
		if !toPipe {
			return errors.New("the private key goes only into a pipe, not to a screen or a file")
		}
		return keygen(out, log)
	case command == "sign" && len(args) == 4:
		key, err := readKey()
		if err != nil {
			return err
		}
		file, err := release.Sign(key, args[1], args[2], args[3])
		if err != nil {
			return err
		}
		_, err = out.Write(file)
		return err
	case command == "verify" && len(args) == 4:
		if err := verify(args[1], args[2], args[3]); err != nil {
			return err
		}
		fmt.Fprintf(log, "release-sign: the signature of %s is good\n", args[2])
		return nil
	}
	return errors.New("usage: release-sign keygen | sign VERSION COMMIT SHA256 | verify DIR VERSION COMMIT")
}

func keygen(out, log io.Writer) error {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	// Without a line break: whoever stores it may keep one.
	if _, err := io.WriteString(out, base64.StdEncoding.EncodeToString(private.Seed())); err != nil {
		return errors.New("the private key was not taken: throw this one away")
	}
	fmt.Fprintln(log, "public half, for keys in internal/release:", base64.StdEncoding.EncodeToString(public))
	return nil
}

// readKey never repeats what it read, in no error either.
func readKey() (ed25519.PrivateKey, error) {
	text := strings.TrimSpace(os.Getenv(keyVariable))
	if text == "" {
		return nil, errors.New(keyVariable + " is empty")
	}
	seed, err := base64.StdEncoding.Strict().DecodeString(text)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New(keyVariable + " is not a release key")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func verify(dir, version, commit string) error {
	checksums, err := os.ReadFile(filepath.Join(dir, "checksums.txt"))
	if err != nil {
		return err
	}
	signature, err := os.ReadFile(filepath.Join(dir, release.SignatureFile))
	if err != nil {
		return err
	}
	signed, err := verifySignature(signature, checksums, version)
	if err != nil {
		return err
	}
	if signed != commit {
		return fmt.Errorf("the signature is for commit %s", signed)
	}
	return nil
}
