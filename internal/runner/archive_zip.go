package runner

import (
	"archive/zip"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

// runnerZIP is a runner archive held open against writers. Only openRunnerZIP
// makes one, so extractRunnerZIP cannot be handed a file opened another way.
type runnerZIP struct{ file *os.File }

func (z *runnerZIP) Close() error { return z.file.Close() }

// extractRunnerZIP checks a held runner ZIP against its SHA-256 digest and
// extracts it into destination, which it creates and which must not exist
// (SPEC §3.6, "Adding one", steps 1 and 2). The digest and the extraction
// both read through the one handle, and the file is never opened again by
// path. Every entry is checked before anything is written. A failed
// extraction removes the tree, or its error names the partial tree it could
// not remove; a panic or a kill leaves the tree behind.
func extractRunnerZIP(held *runnerZIP, digest []byte, destination string) (err error) {
	archive := held.file
	if len(digest) != sha256.Size {
		return errors.New("runner archive needs a SHA-256 digest")
	}
	info, err := archive.Stat()
	if err != nil {
		return err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.NewSectionReader(archive, 0, info.Size())); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(hash.Sum(nil), digest) != 1 {
		return errors.New("runner archive SHA-256 mismatch")
	}
	reader, err := zip.NewReader(archive, info.Size())
	if err != nil {
		return err
	}
	if err := checkZIPEntries(reader.File); err != nil {
		return err
	}
	if err := os.Mkdir(destination, 0700); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		if removeErr := os.RemoveAll(destination); removeErr != nil {
			err = fmt.Errorf("%w; a partial tree is left at %s: %v", err, destination, removeErr)
		}
	}()
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()
	made := make(map[string]bool)
	for _, f := range reader.File {
		name := strings.TrimSuffix(f.Name, "/")
		dir := name
		if !f.Mode().IsDir() {
			dir = path.Dir(name)
		}
		if err := makeZIPDirs(root, dir, made); err != nil {
			return err
		}
		if f.Mode().IsDir() {
			continue
		}
		if err := writeZIPFile(root, name, f); err != nil {
			return fmt.Errorf("runner ZIP entry %q: %w", f.Name, err)
		}
	}
	return nil
}

// zipNode is one path element some entry has claimed, under its exact spelling.
type zipNode struct {
	spelling    string
	dir, listed bool
	children    map[string]*zipNode
}

// checkZIPEntries applies every rule to the whole archive, from its headers
// alone: the caps, the name rules, the entry types, and that no two entries
// claim one name in any case.
func checkZIPEntries(files []*zip.File) error {
	if len(files) > maxArchiveEntries {
		return errors.New("excessive runner archive entries")
	}
	var expanded uint64
	tree := &zipNode{}
	for _, f := range files {
		name := strings.TrimSuffix(f.Name, "/")
		if err := checkZIPName(name); err != nil {
			return fmt.Errorf("unsafe runner ZIP entry %q: %w", f.Name, err)
		}
		kind := f.Mode().Type()
		// 0x400 is FILE_ATTRIBUTE_REPARSE_POINT: a junction or a link.
		if (kind != 0 && kind != fs.ModeDir) || f.ExternalAttrs&0x400 != 0 {
			return fmt.Errorf("unsafe runner ZIP entry %q: not a regular file or directory", f.Name)
		}
		if kind == 0 {
			if f.UncompressedSize64 > maxArchiveBytes-expanded {
				return errors.New("expanded runner archive exceeds size limit")
			}
			expanded += f.UncompressedSize64
		}
		node, parts := tree, strings.Split(name, "/")
		for i, part := range parts {
			last := i == len(parts)-1
			isDir := !last || kind == fs.ModeDir
			// NTFS compares names through its upper-case table. Upper then
			// lower merges every pair Unicode's simple upper-casing merges,
			// and more; create-new files and directories are the backstop.
			key := strings.ToLower(strings.ToUpper(part))
			child := node.children[key]
			switch {
			case child == nil:
				if node.children == nil {
					node.children = make(map[string]*zipNode)
				}
				child = &zipNode{spelling: part, dir: isDir}
				node.children[key] = child
			case child.spelling != part || !child.dir || !isDir || (last && child.listed):
				return fmt.Errorf("unsafe runner ZIP entry %q: its name collides with another entry", f.Name)
			}
			child.listed = child.listed || last
			node = child
		}
	}
	return nil
}

// checkZIPName refuses a name that Windows could resolve to anything other
// than a new file of exactly that name below the destination. It is
// platform-neutral, so every platform's tests cover it.
func checkZIPName(name string) error {
	switch {
	case strings.Contains(name, `\`):
		return errors.New("backslash")
	case strings.Contains(name, ":"):
		return errors.New("colon (a drive letter or an alternate data stream)")
	case path.IsAbs(name):
		return errors.New("absolute path")
	case hasParent(name):
		return errors.New("parent directory")
	}
	for part := range strings.SplitSeq(name, "/") {
		switch {
		case part == "":
			return errors.New("empty path element")
		case strings.HasSuffix(part, ".") || strings.HasSuffix(part, " "):
			return errors.New("trailing dot or space")
		case reservedZIPName(part):
			return errors.New("reserved device name")
		}
	}
	return nil
}

// reservedZIPName reports a DOS device name. Windows reads the part before
// the first dot, less trailing spaces, in any case: NUL, nul.txt and
// "NUL .tar.gz" are all the null device.
func reservedZIPName(part string) bool {
	base, _, _ := strings.Cut(part, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(base) < 4 || (base[:3] != "COM" && base[:3] != "LPT") {
		return false
	}
	port := base[3:]
	return (len(port) == 1 && port[0] >= '0' && port[0] <= '9') || port == "¹" || port == "²" || port == "³"
}

// makeZIPDirs creates dir and its missing parents, each of them new. A
// directory this extraction did not create is never reused: an 8.3 short
// name could otherwise name one that another entry made.
func makeZIPDirs(root *os.Root, dir string, made map[string]bool) error {
	if dir == "." || made[dir] {
		return nil
	}
	if err := makeZIPDirs(root, path.Dir(dir), made); err != nil {
		return err
	}
	made[dir] = true
	return root.Mkdir(dir, 0700)
}

// writeZIPFile creates name new and fills it with the entry's bytes.
func writeZIPFile(root *os.Root, name string, f *zip.File) error {
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return errors.Join(copyZIPEntry(out, in, f.UncompressedSize64), out.Close())
}

// copyZIPEntry copies exactly the declared number of bytes. The caps were
// checked against the declared sizes, so the write holds to them itself
// rather than trust the reader to: it takes at most one byte past the
// declared size, which is enough to catch a lie.
func copyZIPEntry(out io.Writer, in io.Reader, declared uint64) error {
	written, err := io.Copy(out, io.LimitReader(in, int64(declared)+1))
	if err == nil && uint64(written) != declared {
		err = errors.New("not its declared size")
	}
	return err
}
