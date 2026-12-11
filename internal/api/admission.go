package api

// ValidAdmissionClosed accepts the fixed refusal codes in SPEC section 3.6.
func ValidAdmissionClosed(code string) bool {
	switch code {
	case "", "admin_pipe_taken", "runners_pipe_taken", "install_state_unknown", "teardown_in_progress", "enable_pending", "managed_disabled", "host_unavailable", "observed_runner_present", "observed_runner_exposed", "discovery_incomplete":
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
		if (c != "admin_pipe_taken" && c != "runners_pipe_taken") || seen[c] {
			return false
		}
		seen[c] = true
	}
	return true
}
