package api

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAdmissionMixedVersions(t *testing.T) {
	// Legacy decoders ignore new optional fields. No capability is invented.
	type legacyProvision struct {
		Allow []string `json:"allow"`
	}
	type legacyHeartbeat struct {
		Provision *legacyProvision `json:"provision,omitempty"`
	}
	var old legacyHeartbeat
	if err := json.Unmarshal([]byte(`{"provision":{"allow":[],"admission_closed":"managed_disabled"},"degraded":["admin_pipe_taken"]}`), &old); err != nil || old.Provision == nil || len(old.Provision.Allow) != 0 {
		t.Fatal("legacy decode", err)
	}
	var current Heartbeat
	if err := json.Unmarshal([]byte(`{"provision":{"allow":["acme/web"]}}`), &current); err != nil || current.Provision.AdmissionClosed != "" || len(current.Degraded) != 0 {
		t.Fatal("old agent", err)
	}
	raw, err := json.Marshal(Heartbeat{Provision: &ProvisionCapability{Allow: []string{"acme/web"}}})
	if err != nil || strings.Contains(string(raw), "admission_closed") || strings.Contains(string(raw), "degraded") {
		t.Fatal("optional wire fields", err)
	}
	if json.Unmarshal([]byte(`{"provision":{"admission_closed":["managed_disabled","host_unavailable"]}}`), &current) == nil {
		t.Fatal("multiple reasons accepted")
	}
}
