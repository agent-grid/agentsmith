//go:build windows

package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func readWindowsProcessTable(ctx context.Context) ([]windowsProcess, error) {
	const maxTableSize = 64 << 20
	for size := uint32(128 << 10); size <= maxTableSize; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		buf := make([]byte, size)
		var used uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buf[0]), size, &used)
		switch err {
		case nil:
			if used == 0 || used > size {
				return nil, errors.New("invalid Windows process table size")
			}
			return parseWindowsProcessTable(buf[:used])
		case windows.STATUS_INFO_LENGTH_MISMATCH:
			size = max(size*2, used)
		default:
			return nil, fmt.Errorf("read Windows process table: %w", err)
		}
	}
	return nil, errors.New("Windows process table exceeds discovery limit")
}

func parseWindowsProcessTable(table []byte) ([]windowsProcess, error) {
	var processes []windowsProcess
	var entry windows.SYSTEM_PROCESS_INFORMATION
	entrySize := int(unsafe.Sizeof(entry))
	for len(table) >= entrySize {
		p := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&table[0]))
		processes = append(processes, windowsProcess{
			pid: int(p.UniqueProcessID), ppid: int(p.InheritedFromUniqueProcessID),
			image: p.ImageName.String(), created: p.CreateTime,
		})
		if p.NextEntryOffset == 0 {
			runtime.KeepAlive(table)
			return processes, nil
		}
		offset := int(p.NextEntryOffset)
		if offset < entrySize || offset%int(unsafe.Alignof(entry)) != 0 || offset > len(table)-entrySize {
			break
		}
		table = table[offset:]
	}
	return nil, errors.New("invalid Windows process table entry")
}

func readWindowsRunnerProcesses(ctx context.Context) ([]windowsProcess, error) {
	table, err := readWindowsProcessTable(ctx)
	if err != nil {
		return nil, err
	}
	var drives map[string]string
	identified := false
	for i := range table {
		p := &table[i]
		switch strings.ToLower(p.image) {
		case "runner.listener.exe", "runner.worker.exe", "runnerservice.exe":
		default:
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path, err := readWindowsProcessImage(p.pid)
		if err != nil {
			continue // SCM ancestry can still identify the runner.
		}
		if drives == nil {
			drives = windowsDriveDevices()
		}
		p.imageRead = true
		p.root = windowsRunnerRoot(windowsDrivePath(path, drives), p.image)
		identified = true
	}
	if !identified {
		return table, nil
	}

	// Image queries are by PID alone. The process must survive both snapshots
	// with the same creation time before we trust any path obtained between them.
	current, err := readWindowsProcessTable(ctx)
	if err != nil {
		return nil, err
	}
	identifiedProcesses := make(map[int]windowsProcess)
	for _, p := range table {
		if p.imageRead && p.created > 0 {
			identifiedProcesses[p.pid] = p
		}
	}
	for i := range current {
		p := &current[i]
		if known, ok := identifiedProcesses[p.pid]; ok && known.created == p.created {
			p.root = known.root
			p.imageRead = true
		}
	}
	return current, nil
}

func readWindowsProcessImage(pid int) (string, error) {
	// SYSTEM_PROCESS_ID_INFORMATION from the PHNT native API definitions.
	type processIDInformation struct {
		pid   uintptr
		image windows.NTUnicodeString
	}
	for chars := 512; chars <= 32767; chars = min(32767, chars*2) {
		buf := make([]uint16, chars)
		info := processIDInformation{
			pid: uintptr(pid),
			image: windows.NTUnicodeString{
				MaximumLength: uint16(len(buf) * 2),
				Buffer:        &buf[0],
			},
		}
		err := windows.NtQuerySystemInformation(windows.SystemProcessIdInformation,
			unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), nil)
		switch err {
		case nil:
			if int(info.image.Length) > len(buf)*2 || info.image.Length%2 != 0 {
				return "", errors.New("invalid Windows process image length")
			}
			return windows.UTF16ToString(buf[:int(info.image.Length)/2]), nil
		case windows.STATUS_INFO_LENGTH_MISMATCH, windows.STATUS_BUFFER_TOO_SMALL, windows.STATUS_BUFFER_OVERFLOW:
			if chars == 32767 {
				return "", err
			}
		default:
			return "", err
		}
	}
	return "", errors.New("Windows process image exceeds discovery limit")
}

func windowsDriveDevices() map[string]string {
	var volumes [256]uint16 // at most 26 drive letters and their separators
	n, err := windows.GetLogicalDriveStrings(uint32(len(volumes)), &volumes[0])
	drives := make(map[string]string)
	if err != nil || n >= uint32(len(volumes)) {
		return drives
	}
	// GetLogicalDriveStrings returns a sequence of "X:\\", each NUL-terminated.
	for i := 0; i+3 < int(n); i += 4 {
		drive := windows.UTF16ToString(volumes[i : i+2])
		name := [3]uint16{volumes[i], ':', 0}
		var device [1024]uint16
		if _, err := windows.QueryDosDevice(&name[0], &device[0], uint32(len(device))); err == nil {
			if target := windows.UTF16ToString(device[:]); target != "" {
				if previous := drives[target]; previous == "" || drive < previous {
					drives[target] = drive
				}
			}
		}
	}
	return drives
}

func windowsDrivePath(path string, drives map[string]string) string {
	path = strings.TrimPrefix(path, `\??\`)
	path = strings.TrimPrefix(path, `\\?\`)
	var matched, drive string
	for device, letter := range drives {
		if len(device) > len(matched) && len(path) > len(device) && path[len(device)] == '\\' &&
			strings.EqualFold(path[:len(device)], device) {
			matched, drive = device, letter
		}
	}
	if drive != "" {
		return drive + path[len(matched):]
	}
	return path
}

func windowsRunnerRoot(path, image string) string {
	exe := filepath.Clean(windowsDrivePath(path, nil))
	// A registration must supply a local executable. Do not turn a network
	// or device path into a file probe from the agent's account.
	volume := filepath.VolumeName(exe)
	if len(volume) != 2 || volume[1] != ':' || !filepath.IsAbs(exe) || !strings.EqualFold(filepath.Base(exe), image) {
		return ""
	}
	bin := filepath.Dir(exe)
	dir := strings.ToLower(filepath.Base(bin))
	if dir == "bin" || (!strings.EqualFold(image, runnerServiceImage) && strings.HasPrefix(dir, "bin.") && len(dir) > len("bin.")) {
		return filepath.Dir(bin)
	}
	return ""
}
