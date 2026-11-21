package server

import (
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// Round 2, Codex F1: a 3xx without a Location makes curl exit 0 even with
// -L, and before the fix its body reached sh. Every final status other than
// 200 must run nothing, in every paste shell (sh, dash, bash, zsh).

// oddStatus answers with status code, no Location header, and the marker
// script as the body (where the status allows one).
func oddStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(markerScript))
	}
}

var r2NonOKStatuses = []int{
	http.StatusFound,                // 302 without Location: curl exits 0
	http.StatusMovedPermanently,     // 301 without Location
	http.StatusSeeOther,             // 303 without Location
	http.StatusTemporaryRedirect,    // 307 without Location
	http.StatusPermanentRedirect,    // 308 without Location
	http.StatusMultipleChoices,      // 300
	http.StatusCreated,              // 201
	http.StatusNonAuthoritativeInfo, // 203
	http.StatusNoContent,            // 204
	http.StatusPartialContent,       // 206
}

func r2ExpectNothingRuns(t *testing.T, tls bool, env ...string) {
	t.Helper()
	for _, code := range r2NonOKStatuses {
		srv := scriptServer(t, tls, oddStatus(code))
		for kind, cmd := range commands(srv.URL) {
			if ran, err, out := runBootstrap(t, cmd, env...); ran || err == nil {
				t.Errorf("status %d: %s ran or succeeded: ran=%v err=%v %s", code, kind, ran, err, out)
			}
		}
	}
}

func TestR2BootstrapRunsOnlyAfterFinal200HTTP(t *testing.T) {
	needCurl(t)
	r2ExpectNothingRuns(t, false)
}

func TestR2BootstrapRunsOnlyAfterFinal200HTTPS(t *testing.T) {
	needCurl(t)
	good := scriptServer(t, true, serveScript)
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: good.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	env := "CURL_CA_BUNDLE=" + bundle
	if ran, err, out := runBootstrap(t, upgradeCommand(good.URL), env); !ran || err != nil {
		t.Skipf("local curl does not trust CURL_CA_BUNDLE (%v): %s", err, out)
	}
	r2ExpectNothingRuns(t, true, env)
}

// The appended status is stripped exactly: the script runs byte for byte,
// also when it has no trailing newline or itself ends in "200", and its
// arguments arrive intact.
func TestR2BootstrapStripsOnlyTheStatus(t *testing.T) {
	needCurl(t)
	out := filepath.Join(t.TempDir(), "args")
	for name, script := range map[string]string{
		"no trailing newline": "#!/bin/sh\nprintf '%s|' \"$@\" > \"$AS_ARGS\"; : > \"$AS_MARKER\"",
		"ends in 200":         "#!/bin/sh\nprintf '%s|' \"$@\" > \"$AS_ARGS\"; : > \"$AS_MARKER\"\n# 200",
		"ends in 200 no nl":   "#!/bin/sh\nprintf '%s|' \"$@\" > \"$AS_ARGS\"; : > \"$AS_MARKER\"; x=200",
	} {
		srv := scriptServer(t, false, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(script)) })
		_ = os.Remove(out)
		if ran, err, o := runBootstrap(t, upgradeCommand(srv.URL), "AS_ARGS="+out); !ran || err != nil {
			t.Fatalf("%s: did not run: %v %s", name, err, o)
		}
		got, _ := os.ReadFile(out)
		if want := fmt.Sprintf("--upgrade|%s|--allow-http|", srv.URL); string(got) != want {
			t.Fatalf("%s: args %q, want %q", name, got, want)
		}
	}
}
