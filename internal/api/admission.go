package api

// Admission refusal codes, in precedence order (SPEC section 3.6).
const (
	AdmissionAdminPipeTaken        = "admin_pipe_taken"
	AdmissionRunnersPipeTaken      = "runners_pipe_taken"
	AdmissionInstallStateUnknown   = "install_state_unknown"
	AdmissionTeardownInProgress    = "teardown_in_progress"
	AdmissionEnablePending         = "enable_pending"
	AdmissionManagedDisabled       = "managed_disabled"
	AdmissionHostUnavailable       = "host_unavailable"
	AdmissionObservedRunnerPresent = "observed_runner_present"
	AdmissionObservedRunnerExposed = "observed_runner_exposed"
	AdmissionDiscoveryIncomplete   = "discovery_incomplete"
)

// ValidAdmissionClosed accepts the fixed refusal codes in SPEC section 3.6.
func ValidAdmissionClosed(code string) bool {
	switch code {
	case "", AdmissionAdminPipeTaken, AdmissionRunnersPipeTaken, AdmissionInstallStateUnknown, AdmissionTeardownInProgress, AdmissionEnablePending, AdmissionManagedDisabled, AdmissionHostUnavailable, AdmissionObservedRunnerPresent, AdmissionObservedRunnerExposed, AdmissionDiscoveryIncomplete:
		return true
	}
	return false
}

// ValidDegraded accepts at most two distinct control-pipe codes.
func ValidDegraded(codes []string) bool {
	if len(codes) > 2 {
		return false
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if (c != AdmissionAdminPipeTaken && c != AdmissionRunnersPipeTaken) || seen[c] {
			return false
		}
		seen[c] = true
	}
	return true
}
