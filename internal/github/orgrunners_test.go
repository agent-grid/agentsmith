package github

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func orgClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	fake := httptest.NewServer(h)
	t.Cleanup(fake.Close)
	client, err := New(fake.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestOrgJITConfigSendsJSON(t *testing.T) {
	client := orgClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		want := `{"name":"asb-1","runner_group_id":7,"labels":["self-hosted","linux"]}`
		if r.Method != "POST" || r.URL.Path != "/orgs/acme/actions/runners/generate-jitconfig" ||
			r.Header.Get("Content-Type") != "application/json" || string(body) != want {
			t.Errorf("%s %s %q: %s", r.Method, r.URL.Path, r.Header.Get("Content-Type"), body)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"runner":{"id":42},"encoded_jit_config":"FAKE-JIT"}`)
	})
	id, config, err := client.OrgJITConfig(t.Context(), "acme", "asb-1", 7, []string{"self-hosted", "linux"})
	if err != nil || id != 42 || config != "FAKE-JIT" {
		t.Fatalf("got %d, %v", id, err)
	}
}

// Requests without a body stay as they were.
func TestRequestWithoutABodyNamesNoContentType(t *testing.T) {
	client := orgClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "" || r.ContentLength != 0 {
			t.Errorf("content type %q, length %d", r.Header.Get("Content-Type"), r.ContentLength)
		}
		fmt.Fprint(w, `{"token":"FAKE","expires_at":"2030-01-01T00:00:00Z"}`)
	})
	if _, err := client.Registration(t.Context(), "acme/web"); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteOrgRunnerAcceptsOnly204(t *testing.T) {
	for status, want := range map[int]error{204: nil, 200: ErrDecode, 202: ErrDecode} {
		client := orgClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "DELETE" || r.URL.Path != "/orgs/acme/actions/runners/42" {
				t.Errorf("%s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(status)
		})
		if err := client.DeleteOrgRunner(t.Context(), "acme", 42); !errors.Is(err, want) {
			t.Errorf("%d: got %v, want %v", status, err, want)
		}
	}
}

func TestOrgCallsRefuseBadNamesAndIDs(t *testing.T) {
	client := orgClient(t, func(http.ResponseWriter, *http.Request) { t.Error("sent a request") })
	for _, org := range []string{"", "..", "acme/web"} {
		if _, err := client.OrgRunners(t.Context(), org); err == nil {
			t.Errorf("accepted organization %q", org)
		}
	}
	if _, err := client.OrgRunner(t.Context(), "acme", 0); err == nil {
		t.Error("read runner 0")
	}
	if err := client.DeleteOrgRunner(t.Context(), "acme", 0); err == nil {
		t.Error("deleted runner 0")
	}
	if _, err := client.RunnerGroupRepos(t.Context(), "acme", 0); err == nil {
		t.Error("read group 0")
	}
	if _, err := client.RunsForkPRs(t.Context(), "acme"); err == nil {
		t.Error("read a repository without a name")
	}
}
