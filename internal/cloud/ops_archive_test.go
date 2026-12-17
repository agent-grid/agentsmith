package cloud

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestOpsArchive(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "input")
	plain := bytes.Repeat([]byte("sample fleet history"), frameSize/10+1)
	if err := os.WriteFile(src, plain, 0600); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	rand.Read(key)
	encode := func() []byte {
		f, err := os.CreateTemp(dir, "archive-")
		if err != nil {
			t.Fatal(err)
		}
		a, err := newArchive(f, key, true)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.pack("control", src); err != nil {
			t.Fatal(err)
		}
		if err = a.pack("empty", ""); err != nil {
			t.Fatal(err)
		}
		if err = a.seal("end", 0); err != nil {
			t.Fatal(err)
		}
		if err = f.Close(); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	decode := func(data, k []byte, label string) bool {
		t.Helper()
		path := filepath.Join(t.TempDir(), "archive")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		a, err := newArchive(f, k, false)
		if err != nil {
			return false
		}
		dst := path + ".db"
		if ok, err := a.unpack(label, dst); err != nil || !ok {
			return false
		}
		if ok, err := a.unpack("empty", dst); err != nil || ok {
			return false
		}
		if a.finish() != nil {
			return false
		}
		got, err := os.ReadFile(dst)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatal("incorrect plaintext")
		}
		return true
	}
	data := encode()
	if bytes.Contains(data, plain[:50]) || bytes.Equal(data, encode()) {
		t.Fatal("plaintext leak or repeated encryption")
	}
	if !decode(data, key, "control") {
		t.Fatal("round trip failed")
	}
	if decode(data, make([]byte, 32), "control") || decode(data, key, "other") {
		t.Fatal("wrong key or file accepted")
	}
	if decode(data[:len(data)-20], key, "control") || decode(append(data, 0), key, "control") {
		t.Fatal("missing end or trailing data accepted")
	}
	first := len(archiveMagic) + 32
	second := first + 4 + frameSize + 16
	swapped := bytes.Clone(data)
	copy(swapped[first:second], data[second:second+second-first])
	copy(swapped[second:], data[first:second])
	if decode(swapped, key, "control") {
		t.Fatal("reordered frames accepted")
	}
	for _, i := range []int{0, first - 1, first, first + 10, second, len(data) - 1} {
		data[i] ^= 0xff
		if decode(data, key, "control") {
			t.Fatalf("tamper accepted at %d", i)
		}
		data[i] ^= 0xff
	}
}
