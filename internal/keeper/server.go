package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// errUnfit is not silence: the server is there, and may be stopping a machine.
var errUnfit = errors.New("the dashboard's list of holds has another form")

var errNoHolds = errors.New("the dashboard gave no list of holds")

// holdReader asks the dashboard for its holds with a read-only API token.
type holdReader struct {
	url       *url.URL
	tokenFile string
	http      *http.Client
}

// read is one answer of the MCP tool scaler_holds. Whether it may be acted on
// is for Decide to say. errUnfit: it answered in a form this version doesn't know.
func (r *holdReader) read(ctx context.Context) (*Holds, error) {
	token, err := cliutil.ReadSecretFile(r.tokenFile, 1024)
	if err != nil || !strings.HasPrefix(token, "ask_") || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("the token for the dashboard can't be read")
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"scaler_holds","arguments":{}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url.JoinPath("mcp").String(), strings.NewReader(body))
	if err != nil {
		return nil, errors.New("no request for the dashboard")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	status, _, answer, err := fetch(r.http, req)
	if err != nil {
		return nil, errors.New("the dashboard did not answer")
	}
	if status != http.StatusOK {
		return nil, statusError{"the dashboard", status}
	}
	return holdsIn(answer)
}

// answerKeys are the names that decide something, by their folded form.
var answerKeys = func() map[string]string {
	out := map[string]string{}
	for _, k := range []string{"jsonrpc", "id", "method", "result", "error", "code", "message", "isError", "structuredContent", "as_of", "complete", "last_decision_at",
		"hold_label", "holds", "machine_id", "phase", "since", "runners", "github_id", "name", "scope", "labels"} {
		out[fold(k)] = k
	}
	return out
}()

// holdsIn reads the whole answer to our one request. Only an error that the
// dashboard names itself is silence. Anything else that is not exactly the
// expected form is errUnfit, since it may say that a machine is being stopped.
func holdsIn(answer []byte) (*Holds, error) {
	// Valid first: it also bounds how deep the answer goes.
	if !json.Valid(answer) || plainKeys(json.NewDecoder(bytes.NewReader(answer)), func(key string) bool {
		known, ours := answerKeys[fold(key)]
		return !ours || known == key
	}) != nil {
		return nil, errUnfit
	}
	top := object(answer)
	failure, failed := top["error"]
	if raw, done := top["result"]; len(top) != 3 || top["id"] == nil || failed == done || string(top["jsonrpc"]) != `"2.0"` {
		return nil, errUnfit
	} else if failed {
		// It has no id when the dashboard could not read ours.
		e, id := object(failure), string(top["id"])
		if id != "1" && id != "null" || !is[int](e["code"]) || !is[string](e["message"]) {
			return nil, errUnfit
		}
		return nil, errNoHolds
	} else if string(top["id"]) != "1" {
		return nil, errUnfit
	} else {
		top = object(raw)
	}
	content, found := top["structuredContent"]
	if flag, there := top["isError"]; there && string(flag) != "false" {
		if string(flag) != "true" || found {
			return nil, errUnfit
		}
		return nil, errNoHolds
	}
	fields := object(content)
	for _, k := range []string{"as_of", "complete", "hold_label", "holds"} {
		if v := fields[k]; v == nil || string(v) == "null" {
			return nil, errUnfit
		}
	}
	var holds Holds
	if json.Unmarshal(content, &holds) != nil {
		return nil, errUnfit
	}
	return &holds, nil
}

// object is raw's fields as they are there, or nil when it is no object.
func object(raw json.RawMessage) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

// is reports whether raw is there and a T, not null.
func is[T any](raw json.RawMessage) bool {
	var v *T
	return json.Unmarshal(raw, &v) == nil && v != nil
}
