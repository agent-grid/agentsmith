package runner

import (
	"archive/zip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// extractZIP writes only directories and new regular files below an exclusive
// runner root. Windows streams, DOS device names and alternate path spellings
// are invalid even when inspecting a release on Unix.
func extractZIP(archive, destination string) error {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	if len(z.File) > 50000 {
		return errors.New("excessive runner archive entries")
	}
	release, err := pinExtractionDirectory(destination)
	if err != nil {
		return err
	}
	defer release()
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()
	seen := map[string]bool{}
	var remaining uint64 = 2 << 30
	for _, f := range z.File {
		name := strings.TrimSuffix(f.Name, "/")
		if !safeZIPPath(name) || seen[strings.ToLower(name)] || f.ExternalAttrs&0x400 != 0 || (!f.Mode().IsRegular() && !f.Mode().IsDir()) {
			return errors.New("unsafe runner ZIP entry")
		}
		seen[strings.ToLower(name)] = true
		if f.Mode().IsDir() {
			if f.UncompressedSize64 != 0 {
				return errors.New("invalid ZIP directory")
			}
			if err := root.MkdirAll(name, 0755); err != nil {
				return err
			}
			continue
		}
		if f.UncompressedSize64 > remaining {
			return errors.New("expanded runner archive exceeds size limit")
		}
		remaining -= f.UncompressedSize64
		if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
			return err
		}
		if err := writeZIPFile(root, name, f); err != nil {
			return err
		}
	}
	return nil
}

func safeZIPPath(name string) bool {
	if strings.ContainsFunc(name, func(r rune) bool { return r < 32 }) || !fs.ValidPath(name) || name == "." || !filepath.IsLocal(name) || strings.ContainsAny(name, `\:<>"|?*`) {
		return false
	}
	for _, p := range strings.Split(name, "/") {
		if strings.HasSuffix(p, ".") || strings.HasSuffix(p, " ") {
			return false
		}
		base, _, _ := strings.Cut(strings.ToUpper(p), ".")
		base = strings.TrimRight(base, " ")
		switch base {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
			return false
		}
		if strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT") {
			if strings.Contains("|1|2|3|4|5|6|7|8|9|¹|²|³|", "|"+base[3:]+"|") {
				return false
			}
		}
	}
	return true
}

func writeZIPFile(root *os.Root, name string, f *zip.File) error {
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(out, io.LimitReader(in, int64(f.UncompressedSize64)+1))
	if uint64(n) != f.UncompressedSize64 {
		copyErr = errors.Join(copyErr, errors.New("runner ZIP size mismatch"))
	}
	return errors.Join(copyErr, out.Close())
}
