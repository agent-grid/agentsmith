package cloud

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// A backup is a versioned header, random salt, control snapshot, then one
// snapshot per live workspace in control order. There are no paths to unpack.
// Each file ends with an authenticated empty frame. An empty fleet means the
// workspace never opened its store. A distinct final tag closes the archive.
const (
	archiveMagic = "AgentSmithCloud\x01"
	frameSize    = 1 << 20
)

var errArchive = errors.New("cloud backup invalid, incomplete or wrong key")

type archiveStream struct {
	file    *os.File
	aead    cipher.AEAD
	counter uint64
	buf     []byte
}

func newArchive(f *os.File, key []byte, writing bool) (*archiveStream, error) {
	var salt [32]byte
	if writing {
		// crypto/rand.Read fills the buffer or terminates the process.
		// Never substitute a fallback salt when restarting the nonce counter.
		rand.Read(salt[:])
		if _, err := io.WriteString(f, archiveMagic); err != nil {
			return nil, err
		}
		if _, err := f.Write(salt[:]); err != nil {
			return nil, err
		}
	} else {
		var header [len(archiveMagic)]byte
		if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:]) != archiveMagic {
			return nil, errArchive
		}
		if _, err := io.ReadFull(f, salt[:]); err != nil {
			return nil, errArchive
		}
	}
	derived, err := hkdf.Key(sha256.New, key, salt[:], archiveMagic, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &archiveStream{file: f, aead: aead, buf: make([]byte, frameSize+aead.Overhead())}, nil
}

// A fresh derived key per archive and a single sequence across all files
// prevent nonce reuse, frame substitution, duplication and reordering.
func (a *archiveStream) nonce() []byte {
	var n [12]byte
	binary.BigEndian.PutUint64(n[4:], a.counter)
	a.counter++
	return n[:]
}

func (a *archiveStream) seal(label string, size int) error {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(size))
	if _, err := a.file.Write(b[:]); err != nil {
		return err
	}
	data := a.aead.Seal(a.buf[:0], a.nonce(), a.buf[:size], []byte(label))
	_, err := a.file.Write(data)
	return err
}

func (a *archiveStream) pack(label, path string) error {
	if path != "" {
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		for {
			n, err := src.Read(a.buf[:frameSize])
			if n > 0 {
				if e := a.seal(label, n); e != nil {
					return e
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
		}
	}
	return a.seal(label, 0)
}

func (a *archiveStream) open(label string) ([]byte, error) {
	var b [4]byte
	if _, err := io.ReadFull(a.file, b[:]); err != nil {
		return nil, errArchive
	}
	size := binary.BigEndian.Uint32(b[:])
	if size > frameSize {
		return nil, errArchive
	}
	data := a.buf[:int(size)+a.aead.Overhead()]
	if _, err := io.ReadFull(a.file, data); err != nil {
		return nil, errArchive
	}
	raw, err := a.aead.Open(a.buf[:0], a.nonce(), data, []byte(label))
	if err != nil {
		return nil, errArchive
	}
	return raw, nil
}

func (a *archiveStream) unpack(label, path string) (bool, error) {
	chunk, err := a.open(label)
	if err != nil || len(chunk) == 0 {
		return false, err
	}
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false, err
	}
	for err == nil && len(chunk) > 0 {
		if _, err = dst.Write(chunk); err == nil {
			chunk, err = a.open(label)
		}
	}
	return true, errors.Join(err, dst.Close())
}

func (a *archiveStream) finish() error {
	data, err := a.open("end")
	if err != nil || len(data) != 0 {
		return errArchive
	}
	if n, err := a.file.Read(a.buf[:1]); n != 0 || err != io.EOF {
		return errArchive
	}
	return nil
}
