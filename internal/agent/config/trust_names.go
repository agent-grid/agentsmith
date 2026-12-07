package config

import (
	"path/filepath"
	"strings"
)

func validWindowsStateName(name string) bool {
	if !filepath.IsLocal(name) || name == "." || name == ".." ||
		strings.ContainsAny(name, "\\/:*?\"<>|") ||
		strings.IndexFunc(name, func(r rune) bool { return r < 0x20 }) >= 0 ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return false
	}
	// Win32 device aliases stay reserved with an extension, even on
	// versions where filepath.IsLocal accepts the extended name.
	base, _, _ := strings.Cut(name, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT") {
		switch base[3:] {
		case "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return false
		}
	}
	return true
}
