package service

import "testing"

func TestRunnerAccountSelection(t *testing.T) {
	saved := &installAccount{Role: "runner", Name: "build-runner", SID: "recorded"}
	for _, tc := range []struct {
		request string
		record  *installAccount
		want    string
	}{
		{"", nil, defaultRunnerAccount}, {"build-runner", nil, "build-runner"},
		{"", saved, "build-runner"}, {"BUILD-RUNNER", saved, "build-runner"},
		{"other", saved, ""}, {"build-agent", nil, ""}, {`domain\user`, nil, ""}, {"name.", nil, ""},
		{"", &installAccount{Role: "agent", Name: "build-runner", SID: "recorded"}, ""},
	} {
		got, err := runnerAccountName(tc.request, "build-agent", tc.record)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("requested %q: got %q, %v", tc.request, got, err)
		}
	}
}
