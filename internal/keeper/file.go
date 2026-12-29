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
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/mcpbridge"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

const (
	maxFileSize = 1 << 20
	maxMachines = 200 // as many as the scaler's list takes
	maxRunners  = 50  // of one machine
	minLeadS    = 90 * 60
	maxLeadS    = 12 * 3600

	// stopHold is the only hold label, and the one that the server looks for.
	// With another one a runner that a person set aside could look held.
	stopHold = scaler.StopHoldLabel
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

	// Act false: the keeper changes nothing. Only --watch-only runs.
	Act bool `json:"act"`
	Connection
}

// Connection is where the keeper signs in and as whom. It holds paths and
// ids, never a secret. A change needs a restart.
type Connection struct {
	Server ServerAccess  `json:"server"`
	GitHub GitHubAccess  `json:"github"`
	Azure  AzureIdentity `json:"azure"`
	// AlarmFile holds the address of a watcher outside, told after each good
	// round (alarm.go).
	AlarmFile string `json:"alarm_url_file"`
}

type ServerAccess struct {
	URL       string `json:"url"`
	AllowHTTP bool   `json:"allow_http,omitempty"`
	TokenFile string `json:"token_file"` // a read-only API token
}

// GitHubAccess is the App. Its private key never leaves the vault.
type GitHubAccess struct {
	AppID          string `json:"app_id"` // or its client id
	InstallationID int64  `json:"installation_id"`
	VaultKeyID     string `json:"vault_key_id"`
}

type AzureIdentity struct {
	TenantID string `json:"tenant_id"`
	ClientID string `json:"client_id"`
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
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
	// Fixed: GitHub gave it a label of its own, which can't be taken off.
	Fixed bool `json:"-"`
}

var (
	machineRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	nameRE    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	appRE     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	uuidRE    = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	keyRE     = regexp.MustCompile(`^[a-z0-9_]+$`)
	scopeRE   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
)

// validLabel also refuses U+FFFD: the decoder puts it in place of broken text.
func validLabel(s string) bool {
	return s != "" && !strings.ContainsRune(s, utf8.RuneError) && len(s) <= 100 && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == ',' || r == 0x7f })
}

// systemTrust reads owners and modes. Tests replace it.
var systemTrust = config.SystemTrust

// checkPath is the root rule: the file and every folder on its path belong to
// root, and nobody else can write them. Tests replace it.
var checkPath = func(path string) error {
	t := systemTrust()
	t.EUID = 0
	return t.CheckPath(path)
}

// Load reads the list. After an error it is empty, and nothing may be touched.
func Load(path string) (File, error) {
	raw, err := readList(path)
	if err != nil {
		return File{}, err
	}
	return parse(raw)
}

// readList reads a list that only root can have written.
func readList(path string) ([]byte, error) {
	if _, err := os.Lstat(path); err != nil {
		return nil, err
	}
	if err := checkPath(path); err != nil {
		// The reason names a way out that is only the agent's.
		reason, _, _ := strings.Cut(err.Error(), ";")
		return nil, fmt.Errorf("the list and every folder above it must belong to root and be writable by nobody else: %s", reason)
	}
	// Only root can have put it there. A pipe would still hang the open.
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
		return nil, errors.New("the list is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxFileSize {
		return nil, errors.New("the list is too big")
	}
	return raw, nil
}

func parse(raw []byte) (File, error) {
	var f File
	err := strict(raw, &f)
	if err == nil {
		err = f.validate()
	}
	if err != nil {
		return File{}, fmt.Errorf("the list is not valid: %w", err)
	}
	return f, nil
}

// strict decodes a list that has each key once, only known ones, and nothing
// after it.
func strict(raw []byte, dst any) error {
	if err := plainKeys(json.NewDecoder(bytes.NewReader(raw)), keyRE.MatchString); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("something follows it")
	}
	return nil
}

// plainKeys refuses a key that is there twice, in whatever case, or is not fine,
// anywhere in the next value. encoding/json would take the last one without a
// word, and takes K, k and the Kelvin sign for the same letter.
func plainKeys(d *json.Decoder, fine func(key string) bool) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	open, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if open == '{' {
			t, err := d.Token()
			if err != nil {
				return err
			}
			key, _ := t.(string)
			if seen[fold(key)] || !fine(key) {
				return fmt.Errorf("the key %q is there twice or not one of ours", key)
			}
			seen[fold(key)] = true
		}
		if err := plainKeys(d, fine); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func (f File) validate() error {
	switch {
	case f.HoldLabel != stopHold:
		return errors.New("hold_label is not " + stopHold)
	case f.MaxHeld < 1 || f.MaxHeld > maxMachines:
		return fmt.Errorf("max_held is not 1 to %d", maxMachines)
	case f.LeadS < minLeadS || f.LeadS > maxLeadS:
		return fmt.Errorf("lead_s is not %d to %d", minLeadS, maxLeadS)
	case len(f.Machines) == 0 || len(f.Machines) > maxMachines:
		return fmt.Errorf("it needs 1 to %d machines", maxMachines)
	}
	if err := f.Connection.validate(); err != nil {
		return err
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
		case !machineRE.MatchString(m.ID), strings.EqualFold(m.ID, "none"): // the check says "none"
			return fmt.Errorf("machine %d has no valid machine_id", i+1)
		case twice("machine", m.ID):
			return fmt.Errorf("machine %s is there twice", m.ID)
		case !validVMID(m.AzureID):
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
			case !strings.EqualFold(r.Scope, f.org()):
				return fmt.Errorf("machine %s: runner %d is of another organization than the first one", m.ID, r.GitHubID)
			case twice("id", fmt.Sprint(r.Scope, "/", r.GitHubID)), twice("runner", r.Scope+"/"+r.Name):
				return fmt.Errorf("machine %s: runner %d is there twice", m.ID, r.GitHubID)
			case len(r.Labels) == 0:
				return fmt.Errorf("machine %s: runner %d has no labels", m.ID, r.GitHubID)
			}
			labels := map[string]bool{fold(f.HoldLabel): true}
			for _, l := range r.Labels {
				if !validLabel(l) || labels[fold(l)] {
					return fmt.Errorf("machine %s: a label of runner %d is not valid, is there twice or is the hold label", m.ID, r.GitHubID)
				}
				labels[fold(l)] = true
			}
		}
	}
	return nil
}

// org is the one organization of all runners: an App's installation has one.
func (f File) org() string { return f.Machines[0].Runners[0].Scope }

// fullPath also refuses U+FFFD, like validLabel.
func fullPath(p string) bool { return filepath.IsAbs(p) && !strings.ContainsRune(p, utf8.RuneError) }

func (c Connection) validate() error {
	if _, err := mcpbridge.ParseDashboardURL(c.Server.URL, c.Server.AllowHTTP); err != nil {
		return errors.New("server.url is not the address of a dashboard, or needs allow_http")
	}
	switch {
	case strings.ContainsRune(c.Server.URL, utf8.RuneError):
		return errors.New("server.url is not valid")
	case !fullPath(c.AlarmFile):
		return errors.New("alarm_url_file is not a full path")
	case !fullPath(c.Server.TokenFile):
		return errors.New("server.token_file is not a full path")
	case !appRE.MatchString(c.GitHub.AppID):
		return errors.New("github.app_id is not valid")
	case c.GitHub.InstallationID <= 0:
		return errors.New("github.installation_id is not valid")
	case !vaultKeyRE.MatchString(c.GitHub.VaultKeyID):
		return errors.New("github.vault_key_id is not one version of a key in a vault")
	}
	return c.Azure.validate()
}

func (id AzureIdentity) validate() error {
	switch {
	case !uuidRE.MatchString(id.TenantID), !uuidRE.MatchString(id.ClientID):
		return errors.New("azure.tenant_id or azure.client_id is not valid")
	case !fullPath(id.CertFile), !fullPath(id.KeyFile):
		return errors.New("azure.cert_file or azure.key_file is not a full path")
	}
	return nil
}
