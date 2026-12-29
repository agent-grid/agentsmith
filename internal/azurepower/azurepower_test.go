package azurepower

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

var ctx = context.Background()

// ---- the calls that can be sent ----

// TestCalls is the whole list of what the management host can be asked.
// A new entry is a decision, not a refactoring: change both lists together.
func TestCalls(t *testing.T) {
	want := map[op]call{
		opRead:       {"GET", "", "&$expand=instanceView"},
		opStart:      {"POST", "/start", ""},
		opDeallocate: {"POST", "/deallocate", ""},
		opSchedule:   {"GET", "", ""},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// TestSourceSendsOnlyTheCalls reads this package's code: a request is built
// in two places only (the token and the one sender), and no word of a call
// that must never be sent appears outside a comment.
func TestSourceSendsOnlyTheCalls(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	builders := map[string]int{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(gotoken.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range file.Imports {
			if strings.Contains(imp.Path.Value, ".") {
				t.Errorf("import %s: this package is stdlib only", imp.Path.Value)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				switch name := n.Sel.Name; name {
				case "NewRequest", "NewRequestWithContext":
					builders[name]++
				case "MethodPut", "MethodPatch", "MethodDelete", "Get", "Post", "PostForm", "Head":
					if x, ok := n.X.(*ast.Ident); ok && x.Name == "http" {
						t.Errorf("http.%s is not allowed here", name)
					}
				}
			case *ast.BasicLit:
				if n.Kind != gotoken.STRING {
					break
				}
				text, _ := strconv.Unquote(n.Value)
				low := strings.ToLower(text)
				for _, word := range []string{"poweroff", "restart", "redeploy", "reimage", "delete", "runcommand", "capture", "convert"} {
					if strings.Contains(low, word) {
						t.Errorf("string %q names a call that is never sent", text)
					}
				}
				if low == "put" || low == "patch" || low == "get" || low == "post" {
					t.Errorf("method %q is written out: use the http constant, in calls only", text)
				}
			}
			return true
		})
	}
	if !reflect.DeepEqual(builders, map[string]int{"NewRequestWithContext": 2}) {
		t.Fatalf("requests are built at %v, want NewRequestWithContext twice", builders)
	}
}

// ---- vm id ----

func TestVMIDRefusedBeforeAnyRequest(t *testing.T) {
	for _, id := range []string{
		"",
		"build-1",
		testVM + "/",
		testVM + "/powerOff",
		testVM + "/extensions/example",
		testVM + "?api-version=1",
		testVM + "#x",
		testVM + "/../build-2",
		strings.Replace(testVM, "build-1", "..", 1),
		strings.Replace(testVM, "build-1", "a%2Fb", 1),
		strings.Replace(testVM, "build-1", "a b", 1),
		strings.Replace(testVM, "build-1", strings.Repeat("a", 65), 1),
		strings.Replace(testVM, testSub, "example", 1),
		strings.Replace(testVM, "virtualMachines", "virtualMachineScaleSets", 1),
		strings.Replace(testVM, "Microsoft.Compute", "Microsoft.Network", 1),
		"/subscriptions/" + testSub + "/resourceGroups/example",
		"https://example.com" + testVM,
		" " + testVM,
		testVM + "\n",
	} {
		f, c := newFake(t)
		_, err := c.Read(ctx, id)
		wantError(t, err, CodeInvalid, true)
		unexpected := func() { t.Error("invalid VM counted as a management POST") }
		wantError(t, c.Start(ctx, id, unexpected), CodeInvalid, true)
		wantStop(t, c.DeallocateOnce(ctx, id, testRequest, neverLook(t)), StopAnswer{Code: CodeInvalid})
		if f.tokens() != 0 || len(f.sent()) != 0 {
			t.Fatalf("%q: something was sent", id)
		}
	}
}

func TestVMIDInAnyCase(t *testing.T) {
	f, c := newFake(t)
	id := strings.ToUpper(testVM)
	f.on("GET", id, reply(200, vmBody(testVM, `{}`, "PowerState/running")))
	if vm, err := c.Read(ctx, id); err != nil || vm.Power != Running {
		t.Fatalf("read = %v, %v", vm, err)
	}
}

// ---- read ----

func TestReadPower(t *testing.T) {
	for status, want := range map[string]Power{
		"PowerState/running":      Running,
		"PowerState/starting":     Starting,
		"PowerState/stopping":     Stopping,
		"PowerState/deallocating": Stopping,
		"PowerState/deallocated":  Deallocated,
		"PowerState/stopped":      Stopped,
		"powerstate/Running":      Running,
		"PowerState/unknown":      Unknown,
		"PowerState/hibernated":   Unknown,
		"PowerState/":             Unknown,
	} {
		t.Run(status, func(t *testing.T) {
			f, c := newFake(t)
			f.on("GET", testVM, reply(200, vmBody(testVM, `{"example":"yes"}`, status)))
			vm, err := c.Read(ctx, testVM)
			if err != nil || vm.Power != want {
				t.Fatalf("read = %v, %v, want %s", vm, err, want)
			}
			f.wantSent("GET " + testVM + "?" + readQuery)
		})
	}
}

func TestReadWithoutPowerStateIsUnknown(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, reply(200, vmBody(testVM, `{}`)))
	if vm, err := c.Read(ctx, testVM); err != nil || vm.Power != Unknown {
		t.Fatalf("read = %v, %v", vm, err)
	}
}

func TestReadWithoutInstanceViewIsUnknown(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, reply(200, fmt.Sprintf(`{"id":%q,"properties":{}}`, testVM)))
	if vm, err := c.Read(ctx, testVM); err != nil || vm.Power != Unknown {
		t.Fatalf("read = %v, %v", vm, err)
	}
}

func TestReadTwoPowerStatesIsUnknown(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, reply(200, vmBody(testVM, `{}`, "PowerState/deallocated", "PowerState/running")))
	if vm, err := c.Read(ctx, testVM); err != nil || vm.Power != Unknown {
		t.Fatalf("read = %v, %v", vm, err)
	}
}

func TestReadOptionalSize(t *testing.T) {
	for profile, want := range map[string]string{
		`{"vmSize":"Standard_X4_v2"}`: "Standard_X4_v2",
		`{"vmSize":7}`:                "", `{"vmSize":"invalid/size"}`: "", `[]`: "",
	} {
		f, c := newFake(t)
		body := strings.Replace(vmBody(testVM, `{}`, "PowerState/running"), `"vmId":"FAKE"`, `"hardwareProfile":`+profile, 1)
		f.on("GET", testVM, reply(200, body))
		if vm, err := c.Read(ctx, testVM); err != nil || vm.Power != Running || vm.Size != want {
			t.Fatalf("profile %s: read = %v, %v", profile, vm, err)
		}
	}
}

func TestReadTags(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, reply(200, vmBody(testVM, `{"agentsmith":"scaler","pool":"linux"}`, "PowerState/deallocated")))
	vm, err := c.Read(ctx, testVM)
	if err != nil || !reflect.DeepEqual(vm.Tags, map[string]string{"agentsmith": "scaler", "pool": "linux"}) {
		t.Fatalf("read = %v, %v", vm, err)
	}
}

func TestReadNoTagsIsEmptyMap(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, reply(200, vmBody(testVM, `null`, "PowerState/running")))
	vm, err := c.Read(ctx, testVM)
	if err != nil || vm.Tags == nil || len(vm.Tags) != 0 {
		t.Fatalf("read = %#v, %v", vm, err)
	}
}

func TestReadAnswerForAnotherVM(t *testing.T) {
	f, c := newFake(t)
	other := strings.Replace(testVM, "build-1", "build-2", 1)
	f.on("GET", testVM, reply(200, vmBody(other, `{}`, "PowerState/deallocated")))
	_, err := c.Read(ctx, testVM)
	wantError(t, err, CodeUnavailable, true)
}

func TestReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
		code   string
		sends  int
	}{
		{"forbidden", reply(403, azureError("AuthorizationFailed")), CodeForbidden, 1},
		{"not found", reply(404, azureError("ResourceNotFound")), CodeNotFound, 1},
		{"subscription not seen", reply(404, azureError("SubscriptionNotFound")), CodeForbidden, 1},
		{"group not found", reply(404, azureError("ResourceGroupNotFound")), CodeNotFound, 1},
		{"404 that is not Azure's", reply(404, `<html>not found</html>`), CodeUnavailable, 3},
		{"rate limited", reply(429, azureError("TooManyRequests")), CodeRateLimited, 1},
		{"conflict", reply(409, azureError("OperationNotAllowed")), CodeConflict, 1},
		{"bad request", reply(400, azureError("InvalidParameter")), CodeInvalid, 1},
		{"server error", reply(500, azureError("InternalServerError")), CodeUnavailable, 3},
		{"bad gateway", reply(502, `<html>`), CodeUnavailable, 3},
		{"request timeout", reply(408, ``), CodeUnavailable, 3},
		{"redirect", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(307) }, CodeUnavailable, 3},
		{"no answer", cut, CodeUnavailable, 3},
		{"not JSON", reply(200, `<html>`), CodeUnavailable, 3},
		{"tags that are not text", reply(200, fmt.Sprintf(`{"id":%q,"tags":{"a":1}}`, testVM)), CodeUnavailable, 3},
		{"accepted is no answer to a read", reply(202, ``), CodeUnavailable, 3},
		{"too big", reply(200, `{"id":"`+strings.Repeat("a", maxBody)+`"}`), CodeUnavailable, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFake(t)
			f.on("GET", testVM, tc.answer)
			_, err := c.Read(ctx, testVM)
			wantError(t, err, tc.code, true) // a read changes nothing: always definite
			if n := len(f.sent()); n != tc.sends {
				t.Fatalf("sent %d times, want %d", n, tc.sends)
			}
		})
	}
}

func TestReadIsRetriedUntilAnAnswer(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, inTurn(cut, reply(503, ``), reply(200, vmBody(testVM, `{}`, "PowerState/running"))))
	if vm, err := c.Read(ctx, testVM); err != nil || vm.Power != Running {
		t.Fatalf("read = %v, %v", vm, err)
	}
	if !reflect.DeepEqual(f.paused(), readPauses) || len(f.sent()) != 3 {
		t.Fatalf("pauses %v, sent %d", f.paused(), len(f.sent()))
	}
}

// What a bad answer said is not mixed into the next one.
func TestRetryForgetsTheBadAnswer(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, inTurn(reply(200, vmBody(testVM, `{"a":1}`, "PowerState/running")), reply(200, fmt.Sprintf(`{"id":%q}`, testVM))))
	if vm, err := c.Read(ctx, testVM); err != nil || vm.Power != Unknown || vm.UniqueID != "" || len(f.sent()) != 2 {
		t.Fatalf("read = %+v, %v after %d requests", vm, err, len(f.sent()))
	}
}

func TestReadRetriesEndWithTheContext(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, reply(500, ``))
	c.sleep = func(context.Context, time.Duration) bool { return false } // the context ended
	_, err := c.Read(ctx, testVM)
	wantError(t, err, CodeUnavailable, true)
	if len(f.sent()) != 1 {
		t.Fatalf("sent %d times", len(f.sent()))
	}
}

func TestReadWithEndedContextSendsNothing(t *testing.T) {
	f, c := newFake(t)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	c.sleep = sleep
	_, err := c.Read(ended, testVM)
	wantError(t, err, CodeUnavailable, true)
	if len(f.sent()) != 0 {
		t.Fatal("a request was answered")
	}
}

// ---- start (stop_test.go has the stop) ----

type action struct {
	name, suffix string
	run          func(*Client) error
}

var actions = []action{
	{"start", "/start", func(c *Client) error { return c.Start(ctx, testVM, nil) }},
}

func TestActionAccepted(t *testing.T) {
	for _, a := range actions {
		for _, status := range []int{202, 200} {
			t.Run(fmt.Sprint(a.name, status), func(t *testing.T) {
				f, c := newFake(t)
				f.on("POST", testVM+a.suffix, reply(status, ``))
				if err := a.run(c); err != nil {
					t.Fatal(err)
				}
				f.wantSent("POST " + testVM + a.suffix + "?" + postQuery)
			})
		}
	}
}

// TestActionFailures: whatever the answer, the POST went out once.
func TestActionFailures(t *testing.T) {
	for _, a := range actions {
		for _, tc := range []struct {
			name     string
			answer   http.HandlerFunc
			code     string
			definite bool
		}{
			{"forbidden", reply(403, azureError("AuthorizationFailed")), CodeForbidden, true},
			{"not found", reply(404, azureError("ResourceNotFound")), CodeNotFound, true},
			{"404 that is not Azure's", reply(404, ``), CodeUnavailable, false},
			{"rate limited", reply(429, azureError("TooManyRequests")), CodeRateLimited, true},
			{"conflict", reply(409, azureError("OperationNotAllowed")), CodeConflict, true},
			{"bad request", reply(400, azureError("InvalidParameter")), CodeInvalid, true},
			{"server error", reply(500, azureError("InternalServerError")), CodeUnavailable, false},
			{"gateway timeout", reply(504, ``), CodeUnavailable, false},
			{"request timeout", reply(408, ``), CodeUnavailable, false},
			{"redirect", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(307) }, CodeUnavailable, false},
			{"created is not an answer", reply(201, ``), CodeUnavailable, false},
			{"no answer", cut, CodeUnavailable, false},
		} {
			t.Run(a.name+" "+tc.name, func(t *testing.T) {
				f, c := newFake(t)
				f.on("POST", testVM+a.suffix, tc.answer)
				wantError(t, a.run(c), tc.code, tc.definite)
				f.wantSent("POST " + testVM + a.suffix + "?" + postQuery)
				if len(f.paused()) != 0 {
					t.Fatal("a POST waited to be sent again")
				}
			})
		}
	}
}

func TestActionAcceptedWithCutBody(t *testing.T) {
	for _, a := range actions {
		t.Run(a.name, func(t *testing.T) {
			f, c := newFake(t)
			f.on("POST", testVM+a.suffix, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(202)
				_, _ = w.Write([]byte("{"))
				cut(w, r)
			})
			if err := a.run(c); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestActionWithEndedContext(t *testing.T) {
	for _, a := range actions {
		t.Run(a.name, func(t *testing.T) {
			f, c := newFake(t)
			ended, cancel := context.WithCancel(ctx)
			cancel()
			unexpected := func() { t.Error("canceled call counted as a management POST") }
			err := c.Start(ended, testVM, unexpected)
			wantError(t, err, CodeUnavailable, true) // no token, so nothing was sent
			if len(f.sent()) != 0 {
				t.Fatal("a request was answered")
			}
		})
	}
}

// ---- sign-in ----

func TestAssertionNamesTheCertificate(t *testing.T) {
	cfg := testFiles(t)
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(cfg.CertFile)
	block, _ := pem.Decode(raw)
	sum := sha256.Sum256(block.Bytes)
	signed, ok := c.assertion()
	if !ok {
		t.Fatal("no assertion")
	}
	head, _ := base64.RawURLEncoding.DecodeString(strings.Split(signed, ".")[0])
	var header map[string]string
	if json.Unmarshal(head, &header) != nil || header["x5t#S256"] != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Fatalf("header = %s", head)
	}
	if !strings.Contains(c.tokenEndpoint(), "https://login.microsoftonline.com/"+testTenant+"/oauth2/v2.0/token") {
		t.Fatal("token endpoint is not Entra's")
	}
}

func TestTokenIsCached(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, reply(200, vmBody(testVM, `{}`, "PowerState/running")))
	f.on("POST", testVM+"/start", reply(202, ``))
	for range 3 {
		if _, err := c.Read(ctx, testVM); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Start(ctx, testVM, nil); err != nil {
		t.Fatal(err)
	}
	if f.tokens() != 1 {
		t.Fatalf("asked for a token %d times", f.tokens())
	}
}

func TestTokenIsRenewedBeforeItsEnd(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, reply(200, vmBody(testVM, `{}`, "PowerState/running")))
	read := func() {
		t.Helper()
		if _, err := c.Read(ctx, testVM); err != nil {
			t.Fatal(err)
		}
	}
	read()
	f.setNow(testNow.Add(time.Hour - tokenMargin - time.Second))
	read()
	if f.tokens() != 1 {
		t.Fatalf("renewed too early: %d", f.tokens())
	}
	f.setNow(testNow.Add(time.Hour - tokenMargin))
	read()
	if sent := f.sent(); f.tokens() != 2 || sent[2].Auth != "Bearer "+testToken+"-2" {
		t.Fatalf("tokens %d, last auth is not the new token", f.tokens())
	}
}

func TestShortTokenIsUsedHalfItsLife(t *testing.T) {
	f, c := newFake(t)
	f.on("POST", tokenPath, reply(200, tokenBody(testToken, 60)))
	f.on("GET", testVM, reply(200, vmBody(testVM, `{}`, "PowerState/running")))
	for _, after := range []time.Duration{0, 29 * time.Second, 30 * time.Second} {
		f.setNow(testNow.Add(after))
		if _, err := c.Read(ctx, testVM); err != nil {
			t.Fatal(err)
		}
	}
	if f.tokens() != 2 {
		t.Fatalf("asked for a token %d times, want 2", f.tokens())
	}
}

// TestRefusedTokenIsRenewedOnce: a 401 means nothing was done, so the same
// request goes out once more with a new token, a start too. A stop does not.
func TestRefusedTokenIsRenewedOnce(t *testing.T) {
	for _, a := range actions {
		t.Run(a.name, func(t *testing.T) {
			f, c := newFake(t)
			f.on("POST", testVM+a.suffix, inTurn(reply(401, azureError("ExpiredAuthenticationToken")), reply(202, ``)))
			if err := a.run(c); err != nil {
				t.Fatal(err)
			}
			sent := f.sent()
			if len(sent) != 2 || f.tokens() != 2 || sent[0].Auth != "Bearer "+testToken+"-1" || sent[1].Auth != "Bearer "+testToken+"-2" {
				t.Fatalf("sent %d, tokens %d", len(sent), f.tokens())
			}
		})
	}
	t.Run("read", func(t *testing.T) {
		f, c := newFake(t)
		f.on("GET", testVM, inTurn(reply(401, ``), reply(200, vmBody(testVM, `{}`, "PowerState/stopped"))))
		if vm, err := c.Read(ctx, testVM); err != nil || vm.Power != Stopped {
			t.Fatalf("read = %v, %v", vm, err)
		}
		if len(f.sent()) != 2 || f.tokens() != 2 || len(f.paused()) != 0 {
			t.Fatalf("sent %d, tokens %d, pauses %v", len(f.sent()), f.tokens(), f.paused())
		}
	})
}

func TestTokenRefusedTwiceIsCredential(t *testing.T) {
	f, c := newFake(t)
	f.on("POST", testVM+"/start", reply(401, azureError("InvalidAuthenticationToken")))
	observed := 0
	err := c.Start(ctx, testVM, func() {
		observed++
		if f.tokens() != 1 || len(f.sent()) != 0 {
			t.Error("expected dispatch between sign-in and the first POST")
		}
	})
	wantError(t, err, CodeCredential, true)
	if observed != 1 {
		t.Fatalf("observed %d dispatches, want only the first", observed)
	}
	if len(f.sent()) != 2 || f.tokens() != 2 {
		t.Fatalf("sent %d, tokens %d", len(f.sent()), f.tokens())
	}
}

func TestManagementDispatch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		answer     http.HandlerFunc
		code       string
		definite   bool
		wantTokens int
		wantPosts  int
	}{
		{"build failure", nil, CodeInvalid, true, 1, 0},
		{"no response", cut, CodeUnavailable, false, 1, 1},
		{"renewal refused", reply(401, ``), CodeCredential, true, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFake(t)
			f.on("POST", tokenPath, inTurn(reply(200, tokenBody(testToken, 3600)), reply(401, ``)))
			if tc.answer == nil {
				c.management = "://"
			} else {
				f.on("POST", testVM+"/start", tc.answer)
			}
			observed := 0
			err := c.Start(ctx, testVM, func() { observed++ })
			wantError(t, err, tc.code, tc.definite)
			if f.tokens() != tc.wantTokens || len(f.sent()) != tc.wantPosts || observed != tc.wantPosts {
				t.Fatalf("sign-ins %d, POSTs %d, observed %d", f.tokens(), len(f.sent()), observed)
			}
		})
	}
}

// TestSignInFailures: without a token nothing reaches the management host,
// so every one of them is definite.
func TestSignInFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
		code   string
	}{
		{"unknown certificate", reply(401, `{"error":"invalid_client","error_description":"FAKE-ENTRA-MESSAGE"}`), CodeCredential},
		{"unknown tenant", reply(400, `{"error":"invalid_request"}`), CodeCredential},
		{"forbidden", reply(403, `{"error":"unauthorized_client"}`), CodeCredential},
		{"entra busy", reply(400, `{"error":"temporarily_unavailable"}`), CodeUnavailable},
		{"rate limited", reply(429, ``), CodeRateLimited},
		{"server error", reply(500, ``), CodeUnavailable},
		{"redirect", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(302) }, CodeUnavailable},
		{"no answer", cut, CodeUnavailable},
		{"not JSON", reply(200, `<html>`), CodeUnavailable},
		{"no token", reply(200, `{"expires_in":3600}`), CodeUnavailable},
		{"no lifetime", reply(200, `{"access_token":"FAKE-BEARER-TOKEN"}`), CodeUnavailable},
		{"endless lifetime", reply(200, tokenBody(testToken, 8*24*3600)), CodeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFake(t)
			f.on("POST", tokenPath, tc.answer)
			unexpected := func() { t.Error("sign-in counted as a management POST") }
			wantError(t, c.Start(ctx, testVM, unexpected), tc.code, true)
			wantStop(t, c.DeallocateOnce(ctx, testVM, testRequest, neverLook(t)), StopAnswer{Code: tc.code})
			if len(f.sent()) != 0 || f.tokens() != 2 {
				t.Fatalf("management got %d requests, tokens %d", len(f.sent()), f.tokens())
			}
		})
	}
}

func TestExpiredCertificateIsCredentialAndSendsNothing(t *testing.T) {
	f, c := newFake(t)
	if want := testNow.Add(89 * 24 * time.Hour); !c.CertExpires().Equal(want) {
		t.Fatalf("CertExpires = %v, want %v", c.CertExpires(), want)
	}
	f.on("GET", testVM, reply(200, vmBody(testVM, `{}`, "PowerState/running")))
	if _, err := c.Read(ctx, testVM); err != nil { // a token is cached now
		t.Fatal(err)
	}
	for name, at := range map[string]time.Time{
		"at its end":     c.CertExpires(),
		"after its end":  c.CertExpires().Add(time.Hour),
		"before its day": testNow.Add(-25 * time.Hour),
	} {
		f.setNow(at)
		_, err := c.Read(ctx, testVM)
		wantError(t, err, CodeCredential, true)
		unexpected := func() { t.Error("expired certificate counted as a management POST") }
		wantError(t, c.Start(ctx, testVM, unexpected), CodeCredential, true)
		wantStop(t, c.DeallocateOnce(ctx, testVM, testRequest, neverLook(t)), StopAnswer{Code: CodeCredential})
		_, _, err = c.Operation(ctx, testVM, operationRef)
		wantError(t, err, CodeCredential, true)
		if len(f.sent()) != 1 || f.tokens() != 1 {
			t.Fatalf("%s: something was sent", name)
		}
	}
	f.setNow(c.CertExpires().Add(-time.Second))
	if _, err := c.Read(ctx, testVM); err != nil {
		t.Fatalf("a second before its end: %v", err)
	}
}

// ---- nothing leaks ----

// TestNothingLeaks: no error and no print of the client holds the token, the
// assertion, the key, an id, a path or anything Azure answered.
func TestNothingLeaks(t *testing.T) {
	f, c := newFake(t)
	f.on("GET", testVM, reply(403, azureError("AuthorizationFailed")))
	f.on("POST", testVM+"/start", reply(409, azureError("OperationNotAllowed")))
	f.on("POST", testVM+"/deallocate", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Azure-AsyncOperation", c.management+operationRef)
		w.WriteHeader(202)
	})
	_, readErr := c.Read(ctx, testVM)
	var printed []string
	for _, err := range []error{readErr, c.Start(ctx, testVM, nil)} {
		printed = append(printed, err.Error(), fmt.Sprintf("%v %+v %#v", err, err, err))
	}
	stop := c.DeallocateOnce(ctx, testVM, testRequest, yes)
	if stop.Operation == "" {
		t.Fatal("no operation to hide")
	}
	printed = append(printed, fmt.Sprintf("%v %+v %#v", stop, stop, stop))
	f.on("POST", tokenPath, reply(401, `{"error":"invalid_client","error_description":"FAKE-ENTRA-MESSAGE"}`))
	f.setNow(testNow.Add(2 * time.Hour))
	printed = append(printed, c.Start(ctx, testVM, nil).Error())
	key := testKeys()[0]
	secrets := []string{testToken, "eyJ", key.D.String(), key.Primes[0].String(), key.Primes[1].String(),
		fmt.Sprintf("%x", key.D), fmt.Sprintf("%x", key.Primes[0]),
		"FAKE-AZURE-MESSAGE", "FAKE-ENTRA-MESSAGE", "build-1", testSub, testTenant, testClient,
		"oauth2", f.url, "key.pem", "example"}
	secrets = append(secrets, f.tokenBodies()...)
	holds := func(p string, words []string) {
		t.Helper()
		for _, s := range words {
			if strings.Contains(p, s) {
				t.Fatalf("a print holds %.12q...", s)
			}
		}
	}
	for _, p := range printed {
		holds(p, secrets)
	}
	// The client itself, as a pointer, a value and a field: a fixed word.
	type holder struct {
		C *Client
		V Client
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x"} {
		for _, v := range []any{c, *c, holder{c, *c}, &holder{c, *c}, []*Client{c}} {
			p := fmt.Sprintf(verb, v)
			holds(p, secrets)
			if !strings.Contains(p, "azurepower.Client") && !strings.Contains(p, "0x") {
				t.Fatalf("%s prints %.40q", verb, p)
			}
		}
		// The settings too: ids and the paths of both files.
		cfg := Config{TenantID: testTenant, ClientID: testClient, CertFile: "/home/runner/FAKE-CERT-PATH", KeyFile: "/home/runner/FAKE-KEY-PATH"}
		for _, v := range []any{cfg, &cfg, struct{ C Config }{cfg}, &struct{ C *Config }{&cfg}, []Config{cfg}, map[string]Config{"a": cfg}} {
			p := fmt.Sprintf(verb, v)
			holds(p, append(secrets, "FAKE-CERT-PATH", "FAKE-KEY-PATH", "/home"))
			if !strings.Contains(p, "azurepower.Config") && !strings.Contains(p, "0x") {
				t.Fatalf("%s prints %.40q", verb, p)
			}
		}
	}
}

func TestErrorText(t *testing.T) {
	if got := (&Error{Code: CodeConflict, Definite: true}).Error(); got != "azurepower: conflict" {
		t.Fatal(got)
	}
	if got := (&Error{Code: CodeUnavailable}).Error(); got != "azurepower: unavailable (may have happened)" {
		t.Fatal(got)
	}
	var err error = orNil(nil)
	if err != nil {
		t.Fatal("no failure must be a nil error")
	}
}

func TestReadUniqueID(t *testing.T) {
	for input, want := range map[string]string{`"00000000-0000-4000-8000-00000000000a"`: "00000000-0000-4000-8000-00000000000a", "null": "", "7": "", "{}": ""} {
		f, c := newFake(t)
		body := strings.Replace(vmBody(testVM, `{}`, "PowerState/running"), `"vmId":"FAKE"`, `"vmId":`+input, 1)
		f.on("GET", testVM, reply(200, body))
		if vm, err := c.Read(ctx, testVM); err != nil || vm.UniqueID != want || vm.Power != Running {
			t.Fatal("VM identity", err)
		}
	}
}
