package service

import (
	"slices"
	"testing"
)

func TestWindowsJoinServiceArgs(t *testing.T) {
	const url = "https://example.com"
	const path = "token file"
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"token file", []string{url, "--join-token-file", path}, []string{"--join", url, "--join-token-file", path}},
		{"equals and allow HTTP", []string{url, "--allow-http", "--join-token-file=" + path}, []string{"--join", url, "--join-token-file", path, "--allow-http"}},
		{"legacy", []string{url, "-", "--token-file", path}, []string{"--join", url, "--join-token-file", path}},
		{"stdin", []string{url, "-"}, []string{"--join", url}},
		{"missing token source", []string{url}, nil},
		{"missing path", []string{url, "--join-token-file"}, nil},
		{"two token files", []string{url, "--join-token-file", path, "--token-file", path}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := windowsJoinServiceArgs(tc.args)
			if (err != nil) != (tc.want == nil) || !slices.Equal(got, tc.want) {
				t.Fatalf("enroll args = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
