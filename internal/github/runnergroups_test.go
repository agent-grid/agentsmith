package github

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestRunnerGroupPaginationRejectsIncompleteAccess(t *testing.T) {
	for _, tc := range []struct {
		name, link, body string
	}{
		{"missing list", "", `{"total_count":0}`},
		{"missing count", "", `{"runner_groups":[]}`},
		{"truncated list", "", `{"total_count":1,"runner_groups":[]}`},
		{"changed repository", `/orgs/acme/actions/runner-groups?visible_to_repository=other&page=2>; rel="next"`, `{"total_count":1,"runner_groups":[]}`},
		{"changed endpoint", `/orgs/other/actions/runner-groups?visible_to_repository=web&page=2>; rel="next"`, `{"total_count":1,"runner_groups":[]}`},
		{"bound", "", `{"total_count":10001,"runner_groups":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") != "" {
					t.Error("client followed a link outside the requested listing")
				}
				if tc.link != "" {
					w.Header().Set("Link", "<"+testutil.FakeURL(r)+tc.link)
				}
				fmt.Fprint(w, tc.body)
			}))
			defer fake.Close()
			client, err := New(fake.URL, "asa_TESTTOKEN", "test")
			if err != nil {
				t.Fatal(err)
			}
			if groups, err := client.RunnerGroups(t.Context(), "acme", "web"); !errors.Is(err, ErrPagination) || groups != nil {
				t.Fatalf("accepted incomplete listing: %v, %v", groups, err)
			}
		})
	}
}
