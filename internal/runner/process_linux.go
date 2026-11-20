package runner

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

func kernelProcess(pid int) (processIdentity, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return processIdentity{}, syscall.ESRCH
		}
		return processIdentity{}, err
	}
	// The comm field is in parentheses and can itself contain spaces or ')'.
	_, tail, ok := strings.Cut(string(data), "(")
	end := strings.LastIndexByte(tail, ')')
	if !ok || end < 0 {
		return processIdentity{}, errors.New("invalid process stat")
	}
	fields := strings.Fields(tail[end+1:])
	if len(fields) < 20 {
		return processIdentity{}, errors.New("incomplete process stat")
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return processIdentity{}, syscall.ESRCH
	}
	group, groupErr := strconv.Atoi(fields[2])
	session, sessionErr := strconv.Atoi(fields[3])
	start, startErr := strconv.ParseInt(fields[19], 10, 64)
	if groupErr != nil || sessionErr != nil || startErr != nil || start <= 0 {
		return processIdentity{}, errors.New("invalid process identity")
	}
	return processIdentity{group: group, session: session, start: start}, nil
}
