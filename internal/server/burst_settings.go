package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Changing Settings.burst (SPEC.md §3.8 "Settings it adds"): which change
// needs the password, and what is refused for the VMs that exist.

// burstChange is the burst part of one PATCH /api/ui/settings.
type burstChange struct {
	set       api.BurstSettings
	modeOnly  bool // only the mode was sent: everything else stays
	keepAzure bool // azure was not sent
	limits    bool // the three limits were sent
	noVMs     bool // and which one was not
	noHours   bool
	noUSD     bool
	confirm   bool // confirm_limits
	password  string
	public    map[string]bool // the repositories known to be public
}

// parseBurstChange reads the burst object, nil when none was sent.
func parseBurstChange(raw json.RawMessage, in api.SettingsPatch) (*burstChange, error) {
	if !jsonSent(raw) {
		return nil, nil
	}
	c := &burstChange{confirm: in.ConfirmLimits, password: in.Password}
	var keys map[string]json.RawMessage
	var sent struct {
		Azure            json.RawMessage `json:"azure"`
		MaxVMs           json.RawMessage `json:"max_vms"`
		MaxVMHoursPerDay json.RawMessage `json:"max_vm_hours_per_day"`
		MaxUSDPerDay     json.RawMessage `json:"max_usd_per_day"`
	}
	for _, dst := range []any{&c.set, &sent, &keys} {
		if err := json.Unmarshal(raw, dst); err != nil {
			return nil, err
		}
	}
	_, mode := keys["mode"]
	c.modeOnly = mode && len(keys) == 1
	c.keepAzure = sent.Azure == nil // null is sent, and removes it
	c.noVMs, c.noHours, c.noUSD = !jsonSent(sent.MaxVMs), !jsonSent(sent.MaxVMHoursPerDay), !jsonSent(sent.MaxUSDPerDay)
	c.limits = !c.noVMs && !c.noHours && !c.noUSD
	return c, nil
}

// jsonSent: the field was in the body and not null.
func jsonSent(raw json.RawMessage) bool { return raw != nil && string(raw) != "null" }

// clean validates what was sent. It says nothing about what is stored or
// about the password.
func (c *burstChange) clean() (err error) {
	check := c.set
	if c.modeOnly {
		check = api.DefaultBurstSettings()
		check.Mode = c.set.Mode
	} else if check.Mode == api.BurstOn {
		// A missing limit is burst_limits, after the password, not a 400. A
		// default stands in for it here; apply refuses before it is stored.
		def := api.DefaultBurstSettings()
		if c.noVMs {
			check.MaxVMs = def.MaxVMs
		}
		if c.noHours {
			check.MaxVMHoursPerDay = def.MaxVMHoursPerDay
		}
		if c.noUSD {
			check.MaxUSDPerDay = def.MaxUSDPerDay
		}
	}
	c.set, err = cleanBurstSettings(check)
	return err
}

// errBurstPassword: the change needs the admin password.
var errBurstPassword = errors.New("the admin password is needed")

// conflictError is a 409 with its code.
type conflictError struct{ code, msg string }

func (e *conflictError) Error() string { return e.msg }

// apply turns the stored settings into the new ones, or refuses. Up to the
// password check nothing depends on whether a password is right; everything
// after it is for someone who has it, or a change that needs none.
func (c *burstChange) apply(cur api.BurstSettings, confirmed bool, live func() (bool, error)) (api.BurstSettings, error) {
	next := c.set
	if c.modeOnly {
		next = cur
		next.Mode = c.set.Mode
	} else if c.keepAzure {
		next.Azure = cur.Azure
	}
	rest := next
	rest.Mode = cur.Mode
	onlyMode := reflect.DeepEqual(rest, cur)
	if (next.Mode == api.BurstOn || cur.Mode == api.BurstOn && !onlyMode) && !confirmed {
		return cur, errBurstPassword
	}
	if next.Mode == api.BurstOn && (!c.limits || cur.Mode != api.BurstOn && !c.confirm) {
		return cur, &conflictError{"burst_limits", "To turn on-demand VMs on, send max_vms, max_usd_per_day and max_vm_hours_per_day with confirm_limits: true."}
	}
	// A saved pool whose repository turned public blocks no other change.
	named := func(pools []api.BurstPool, repo string) bool {
		return slices.ContainsFunc(pools, func(p api.BurstPool) bool { return slices.Contains(p.Repos, repo) })
	}
	for i, p := range next.Pools {
		for _, repo := range p.Repos {
			if c.public[repo] && !named(cur.Pools, repo) {
				return cur, &conflictError{"burst_public_repo", fmt.Sprintf("pool %d: %s is public. Public repositories get no on-demand VMs.", i+1, repo)}
			}
		}
	}
	if !sameAzureAccount(cur.Azure, next.Azure) {
		exist, err := live()
		if err != nil {
			return cur, err
		}
		if exist {
			return cur, &conflictError{"burst_vms_exist", "On-demand VMs still exist or are being deleted, so the Azure subscription, tenant, client and resource group can't change. Try again when they are gone."}
		}
	}
	// The one place that keeps burst from being turned on. It comes last.
	if next.Mode == api.BurstOn {
		return cur, &conflictError{"burst_unavailable", "This version can only show what it would start (dry run). It can't create cloud VMs yet."}
	}
	return next, nil
}

// sameAzureAccount: the VMs of a are found and deleted with b as well. Azure
// compares all four without regard to case.
func sameAzureAccount(a, b *api.AzureSettings) bool {
	if a == nil || b == nil {
		return a == b
	}
	ids := func(s *api.AzureSettings) []string {
		return []string{s.SubscriptionID, s.TenantID, s.ClientID, s.ResourceGroup}
	}
	return slices.EqualFunc(ids(a), ids(b), strings.EqualFold)
}

// saveBurst applies the change, or answers the request and returns false. The
// stored mode decides whether a password is needed, so the store's
// transaction asks for it: the password is then checked outside and the change
// tried once more.
func (s *Server) saveBurst(w http.ResponseWriter, r *http.Request, c *burstChange) bool {
	var err error
	if c.public, err = s.publicRepos(r.Context(), s.Now()); err != nil {
		s.internalError(w, r, err)
		return false
	}
	save := func(hash string) error {
		return s.Store.UpdateBurstSettings(r.Context(), hash, store.ActorDashboard, s.Now(),
			func(cur api.BurstSettings, live func() (bool, error)) (api.BurstSettings, error) {
				return c.apply(cur, hash != "", live)
			})
	}
	err = save("")
	if errors.Is(err, errBurstPassword) {
		hash := s.confirmedPasswordHash(w, r, nil, func() string { return c.password }, "burst settings")
		if hash == "" {
			return false
		}
		err = save(hash)
	}
	var conflict *conflictError
	switch {
	case err == nil:
		return true
	case errors.As(err, &conflict):
		writeError(w, http.StatusConflict, conflict.code, conflict.msg)
	case errors.Is(err, store.ErrPasswordChanged):
		writeError(w, http.StatusUnauthorized, "unauthorized", "The admin password changed; sign in again.")
	default:
		s.internalError(w, r, err)
	}
	return false
}
