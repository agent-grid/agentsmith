package runner

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// openRunnerZIP opens a downloaded runner archive once, for reading, sharing
// reads only. Windows refuses the open while anyone holds the file for
// writing, and until this handle closes nobody can open the file for writing,
// rename it or delete it. extractRunnerZIP reads the digest and the entries
// through this handle (SPEC §3.6, "Adding one", step 1).
func openRunnerZIP(name string) (*runnerZIP, error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(namePtr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		windows.CloseHandle(handle)
		return nil, errors.New("runner archive is not a regular file")
	}
	return &runnerZIP{os.NewFile(uintptr(handle), name)}, nil
}
