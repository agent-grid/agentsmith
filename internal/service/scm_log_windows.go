package service

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/redact"
)

const serviceLogLimit = 10 << 20

func runSCMAgent(ctx context.Context, ready func(), run func(context.Context, func()) error, admin func(context.Context) error) error {
	home, err := config.Home()
	if err != nil {
		return err
	}
	if err := config.SystemTrust().CheckPath(home); err != nil {
		return err
	}
	dir := filepath.Join(home, "logs")
	if err := config.MakePrivateDirs(dir); err != nil {
		return err
	}
	if err := config.SystemTrust().CheckPath(dir); err != nil {
		return err
	}
	output := &serviceLog{path: filepath.Join(dir, "agent.log")}
	previous := log.Writer()
	log.SetOutput(output)
	defer log.SetOutput(previous)
	if admin != nil {
		adminCtx, stopAdmin := context.WithCancel(ctx)
		defer stopAdmin()
		go superviseAdmin(adminCtx, admin, 10*time.Second, log.Print)
	}
	err = run(ctx, ready)
	if err != nil {
		log.Print(err)
	}
	return err
}

// The standard logger serializes writes. Open and close for each entry so
// Windows never has to rename a file opened by the service.
type serviceLog struct{ path string }

func (l *serviceLog) Write(p []byte) (int, error) {
	entry := redact.String(string(p))
	fi, err := os.Lstat(l.path)
	switch {
	case err == nil:
		if err := config.SystemTrust().CheckPath(l.path); err != nil {
			return 0, err
		}
		if fi.Size()+int64(len(entry)) > serviceLogLimit {
			if err := rotateServiceLog(l.path); err != nil {
				return 0, err
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return 0, err
	}
	// Created with the agent home's DACL, not the service token's default
	// one, which has no entry for Administrators (#365).
	file, err := config.OpenPrivateAppend(l.path)
	if err != nil {
		return 0, err
	}
	_, writeErr := file.WriteString(entry)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return 0, err
	}
	return len(p), nil
}

func rotateServiceLog(path string) error {
	if err := os.Remove(path + ".2"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(path+".1", path+".2"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(path, path+".1")
}
