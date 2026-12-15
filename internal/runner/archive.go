package runner

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
)

// Caps on what one runner archive may expand to, in any format.
const (
	maxArchiveEntries = 50000
	maxArchiveBytes   = 2 << 30
)

func extractArchive(archive, destination string) error {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gzipReader.Close()
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()

	type symlink struct{ name, target string }
	var links []symlink
	dirs := make(map[string]os.FileMode)
	entries := make(map[string]bool)
	tarReader := tar.NewReader(gzipReader)
	var expanded int64
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean(header.Name)
		if path.IsAbs(header.Name) || hasParent(header.Name) || (name == "." && header.Typeflag != tar.TypeDir) {
			return errors.New("unsafe runner archive path")
		}
		if name == "." {
			continue
		}
		if entries[name] || len(entries) >= maxArchiveEntries {
			return errors.New("duplicate or excessive runner archive entries")
		}
		entries[name] = true
		if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
			return err
		}
		mode := os.FileMode(header.Mode).Perm()
		switch header.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0755); err != nil {
				return err
			}
			dirs[name] = mode
		case tar.TypeReg:
			if header.Size < 0 || header.Size > maxArchiveBytes-expanded {
				return errors.New("expanded runner archive exceeds size limit")
			}
			expanded += header.Size
			out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tarReader)
			chmodErr := out.Chmod(mode)
			closeErr := out.Close()
			if err := errors.Join(err, chmodErr, closeErr); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if header.Linkname == "" || path.IsAbs(header.Linkname) {
				return errors.New("unsafe runner archive symlink")
			}
			links = append(links, symlink{name, header.Linkname})
		default:
			return fmt.Errorf("unsupported runner archive entry type %d", header.Typeflag)
		}
	}
	// Write links last so regular entries never traverse an archive symlink.
	for _, link := range links {
		if err := root.Symlink(link.target, link.name); err != nil {
			return err
		}
	}
	for _, link := range links {
		if _, err := root.Stat(link.name); err != nil {
			return errors.New("runner archive symlink target is missing or outside the root")
		}
	}

	names := make([]string, 0, len(dirs))
	for name := range dirs {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	for _, name := range names {
		if err := root.Chmod(name, dirs[name]); err != nil {
			return err
		}
	}
	return nil
}

func hasParent(name string) bool {
	for element := range strings.SplitSeq(name, "/") {
		if element == ".." {
			return true
		}
	}
	return false
}
