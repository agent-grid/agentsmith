//go:build windows

package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/agent-grid/agentsmith/internal/platform"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func ListProcesses(ctx context.Context) ([]Process, error) {
	scan, err := ScanProcesses(ctx)
	if err != nil {
		return nil, err
	}
	if scan.Incomplete {
		return nil, errors.New("Windows runner discovery is incomplete")
	}
	return scan.Processes, nil
}

func ScanProcesses(ctx context.Context) (Scan, error) {
	return scanWindowsRunners(ctx, listWindowsRunnerServices, readWindowsRunnerProcesses)
}

var deniedRunnerServices sync.Map

func listWindowsRunnerServices(ctx context.Context) ([]windowsRunnerService, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// mgr.Connect and mgr.OpenService request all access. Use query-only
	// handles with the manager's enumeration and service query methods.
	handle, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_ENUMERATE_SERVICE|windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, fmt.Errorf("open service control manager for discovery: %w", err)
	}
	manager := mgr.Mgr{Handle: handle}
	defer manager.Disconnect()

	names, err := manager.ListServices()
	if err != nil {
		return nil, fmt.Errorf("enumerate Windows services: %w", err)
	}
	sort.Strings(names)
	var services []windowsRunnerService
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !isWindowsRunnerService(name) {
			continue
		}
		service, err := queryWindowsRunnerService(handle, name)
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) || errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
			continue // unregistered after enumeration
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			if _, logged := deniedRunnerServices.LoadOrStore(strings.ToLower(name), struct{}{}); !logged {
				log.Print("Windows runner service query denied")
			}
			services = append(services, windowsRunnerService{restricted: true})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("query Windows runner service: %w", err)
		}
		if service.root != "" {
			services = append(services, service)
		}
	}
	return services, ctx.Err()
}

func queryWindowsRunnerService(manager windows.Handle, name string) (windowsRunnerService, error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return windowsRunnerService{}, err
	}
	handle, err := windows.OpenService(manager, namePtr, windows.SERVICE_QUERY_CONFIG|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return windowsRunnerService{}, err
	}
	service := mgr.Service{Handle: handle}
	defer service.Close()
	cfg, err := service.Config() // includes the service account, which stays local
	if err != nil {
		return windowsRunnerService{}, err
	}
	var now windows.Filetime
	windows.GetSystemTimePreciseAsFileTime(&now)
	status, err := service.Query()
	if err != nil {
		return windowsRunnerService{}, err
	}
	root := windowsServiceRoot(cfg.BinaryPathName)
	if root == "" {
		return windowsRunnerService{}, nil
	}
	record := windowsRunnerService{name: name, root: root, queriedAt: int64(now.HighDateTime)<<32 | int64(now.LowDateTime)}
	switch status.State {
	case svc.Running, svc.PausePending, svc.Paused, svc.ContinuePending:
		// Windows only guarantees the PID is valid in these states.
		record.pid = int(status.ProcessId)
	}
	return record, nil
}

func windowsServiceRoot(imagePath string) string {
	args, err := windows.DecomposeCommandLine(strings.TrimSpace(imagePath))
	if err != nil || len(args) == 0 {
		return ""
	}
	return windowsRunnerRoot(args[0], runnerServiceImage)
}

func openRunnerIdentity(path string) (*os.File, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(pathPtr, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &info)
	if err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(handle)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("runner identity is a reparse point")
	}
	return os.NewFile(uintptr(handle), path), nil
}

func bootID() (string, error) {
	return "", fmt.Errorf("reading the boot id is %w", platform.ErrNotOnWindows)
}

// ProcHidden describes Unix process-list visibility. Windows scans report
// their visibility directly from the process table and SCM.
var ProcHidden = func() (bool, error) {
	return true, fmt.Errorf("reading process visibility is %w", platform.ErrNotOnWindows)
}
