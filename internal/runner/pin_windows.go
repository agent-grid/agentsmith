package runner

import (
	"errors"
	"golang.org/x/sys/windows"
	"path/filepath"
	"strings"
)

// Hold every directory without delete sharing while a subprocess or a ZIP
// reader resolves a path string. Each next component is opened only after
// its parent is pinned. A junction, including one in an ancestor, is refused.
func pinDirectories(path string) (func(), error) {
	vol := filepath.VolumeName(path)
	if len(vol) != 2 || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("expected an absolute local directory")
	}
	var held []windows.Handle
	release := func() {
		for i := len(held) - 1; i >= 0; i-- {
			windows.CloseHandle(held[i])
		}
	}
	current := vol + `\`
	for _, part := range append([]string{""}, strings.Split(strings.TrimPrefix(path, current), `\`)...) {
		if part != "" {
			current = filepath.Join(current, part)
		}
		p, err := windows.UTF16PtrFromString(current)
		if err != nil {
			release()
			return nil, err
		}
		h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			release()
			return nil, err
		}
		held = append(held, h)
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != windows.FILE_ATTRIBUTE_DIRECTORY {
			release()
			return nil, errors.New("invalid pinned runner directory")
		}
	}
	return release, nil
}

func pinExtractionDirectory(path string) (func(), error) { return pinDirectories(path) }
