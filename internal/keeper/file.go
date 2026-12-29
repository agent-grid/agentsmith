// Package keeper is `agentsmith keeper` (SPEC.md "The keeper"): it sets and
// restores the labels of the runners an administrator listed. It decides
// nothing about a machine: whether one may stop is the server's part.
package keeper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"strings"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/azurepower"
)

const (
	maxFileSize = 1 << 20
	maxMachines = 200 // as many as the scaler's list takes
	maxRunners  = 50  // of one machine
	minLeadS    = 90 * 60
	maxLeadS    = 12 * 3600
)

// DefaultPath is the list, beside provision.json (SPEC.md §3.5).
func DefaultPath() string {
	if runtime.GOOS == "darwin" {
		return "/Library/Application Support/agentsmith/keeper.json"
	}
	return "/etc/agentsmith/keeper.json"
}

// File is the opt-in: what the keeper may touch, and nothing else.
type File struct {
	HoldLabel string    `json:"hold_label"`
	MaxHeld   int       `json:"max_held"` // the most machines held at once, whatever the server asks
	LeadS     int       `json:"lead_s"`   // how far ahead the shutdown time is moved
	Machines  []Machine `json:"machines"`
}

// Machine is one listed machine with every runner it has.
type Machine struct {
	ID      string   `json:"machine_id"`
	AzureID string   `json:"azure_id"`
	Runners []Runner `json:"runners"`
}

// Runner is a runner with its labels: the normal ones in the file and in a
// hold, the present ones in what GitHub shows.
type Runner struct {
	GitHubID int64    `json:"github_id"`
	Name     string   `json:"name"`
	Scope    string   `json:"scope"` // the organization
	Labels   []string `json:"labels"`
}

var (
	machineRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	nameRE    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	scopeRE   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
)

func validLabel(s string) bool {
	return s != "" && len(s) <= 100 && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == ',' || r == 0x7f })
}

// checkPath is the root rule: the file and every folder on its path belong to
// root, and nobody else can write them. Tests replace it.
var checkPath = func(path string) error {
	t := config.SystemTrust()
	t.EUID = 0
	return t.CheckPath(path)
}

// Load reads the list. After an error it is empty, and nothing may be touched.
func Load(path string) (File, error) {
	if _, err := os.Lstat(path); err != nil {
		return File{}, err
	}
	if err := checkPath(path); err != nil {
		return File{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return File{}, err
	}
	if len(raw) > maxFileSize {
		return File{}, errors.New("the list is too big")
	}
	return parse(raw)
}

func parse(raw []byte) (File, error) {
	var f File
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&f); err != nil {
		return File{}, fmt.Errorf("the list is not valid: %w", err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return File{}, errors.New("the list is not valid: something follows it")
	}
	if err := f.validate(); err != nil {
		return File{}, fmt.Errorf("the list is not valid: %w", err)
	}
	return f, nil
}

func (f File) validate() error {
	switch {
	case !validLabel(f.HoldLabel):
		return errors.New("hold_label is not a label")
	case f.MaxHeld < 1 || f.MaxHeld > maxMachines:
		return fmt.Errorf("max_held is not 1 to %d", maxMachines)
	case f.LeadS < minLeadS || f.LeadS > maxLeadS:
		return fmt.Errorf("lead_s is not %d to %d", minLeadS, maxLeadS)
	case len(f.Machines) == 0 || len(f.Machines) > maxMachines:
		return fmt.Errorf("it needs 1 to %d machines", maxMachines)
	}
	// GitHub and Azure compare names without case.
	seen := map[string]bool{}
	twice := func(kind, value string) bool {
		key := kind + "\x00" + strings.ToLower(value)
		was := seen[key]
		seen[key] = true
		return was
	}
	for i, m := range f.Machines {
		switch {
		case !machineRE.MatchString(m.ID):
			return fmt.Errorf("machine %d has no valid machine_id", i+1)
		case twice("machine", m.ID):
			return fmt.Errorf("machine %s is there twice", m.ID)
		case !azurepower.ValidVMID(m.AzureID):
			return fmt.Errorf("machine %s: azure_id is not the id of one VM", m.ID)
		case twice("vm", m.AzureID):
			return fmt.Errorf("machine %s: its azure_id is there twice", m.ID)
		case len(m.Runners) == 0 || len(m.Runners) > maxRunners:
			return fmt.Errorf("machine %s needs 1 to %d runners", m.ID, maxRunners)
		}
		for j, r := range m.Runners {
			switch {
			case r.GitHubID <= 0:
				return fmt.Errorf("machine %s: runner %d has no github_id", m.ID, j+1)
			case !nameRE.MatchString(r.Name):
				return fmt.Errorf("machine %s: runner %d has no valid name", m.ID, r.GitHubID)
			case !scopeRE.MatchString(r.Scope):
				return fmt.Errorf("machine %s: the scope of runner %d is not an organization", m.ID, r.GitHubID)
			case twice("id", fmt.Sprint(r.GitHubID)), twice("runner", r.Scope+"/"+r.Name):
				return fmt.Errorf("machine %s: runner %d is there twice", m.ID, r.GitHubID)
			case len(r.Labels) == 0:
				return fmt.Errorf("machine %s: runner %d has no labels", m.ID, r.GitHubID)
			}
			labels := map[string]bool{strings.ToLower(f.HoldLabel): true}
			for _, l := range r.Labels {
				if !validLabel(l) || labels[strings.ToLower(l)] {
					return fmt.Errorf("machine %s: a label of runner %d is not valid, is there twice or is the hold label", m.ID, r.GitHubID)
				}
				labels[strings.ToLower(l)] = true
			}
		}
	}
	return nil
}
