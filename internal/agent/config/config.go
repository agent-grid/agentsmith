// Package config manages the agent's local configuration shared by CLI commands.
package config

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const Removing = "removing"

type Config struct {
	ServerURL   string     `json:"server_url"`
	MachineID   string     `json:"machine_id"`
	AgentToken  string     `json:"agent_token"`
	AllowHTTP   bool       `json:"allow_http"`
	DisplayName string     `json:"display_name,omitempty"`
	Managed     []Managed  `json:"managed"`
	Observe     []Observed `json:"observe"`
}

type Managed struct {
	Name    string   `json:"name"`
	Repo    string   `json:"repo"`
	Version string   `json:"version"`
	Labels  []string `json:"labels,omitempty"`
	State   string   `json:"state,omitempty"`
}

type Observed struct {
	Root string `json:"root"`
	Name string `json:"name"`
	Repo string `json:"repo,omitempty"`
	ID   int64  `json:"github_runner_id,omitempty"`
}

func Home() (string, error) {
	if path := os.Getenv("AGENTSMITH_HOME"); path != "" {
		return filepath.Abs(path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".agentsmith"), nil
}

func EnsureHome(home string) error {
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(home)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("agent home must be a directory with permissions 0700")
	}
	return nil
}

func Load(home string) (Config, error) {
	var cfg Config
	file, err := os.OpenFile(filepath.Join(home, "agent.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return cfg, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return cfg, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 1<<20 {
		return cfg, errors.New("agent.json must be a regular file with permissions 0600 and at most 1 MiB")
	}
	if err := json.NewDecoder(file).Decode(&cfg); err != nil {
		return Config{}, errors.New("invalid agent.json")
	}
	return cfg, nil
}

// Update serializes read-modify-write operations across processes.
func Update(home string, change func(*Config) error) error {
	lock, err := Lock(home, "config", false)
	if err != nil {
		return err
	}
	defer lock.Close()
	cfg, err := Load(home)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := change(&cfg); err != nil {
		return err
	}
	file, err := os.CreateTemp(home, ".agent-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(cfg); err != nil {
		file.Close()
		return errors.New("could not encode agent.json")
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(home, "agent.json"))
}

// Lock releases the lock when its returned file is closed.
func Lock(home, name string, nonblocking bool) (*os.File, error) {
	if err := EnsureHome(home); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(home, "."+name+".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	flags := syscall.LOCK_EX
	if nonblocking {
		flags |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(file.Fd()), flags); err != nil {
		file.Close()
		return nil, fmt.Errorf("acquire %s lock: %w", name, err)
	}
	return file, nil
}

func ReadToken(in io.Reader) (string, error) {
	line, err := bufio.NewReaderSize(in, 4096).ReadSlice('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", errors.New("could not read token from stdin")
	}
	token := strings.TrimSpace(string(line))
	if token == "" {
		return "", errors.New("token on stdin is empty")
	}
	return token, nil
}
