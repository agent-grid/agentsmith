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
	for _, k := range []string{"jsonrpc", "id", "result", "error", "isError", "structuredContent", "as_of", "complete", "last_decision_at",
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
	var out struct {
		Version string `json:"jsonrpc"`
		ID      *int   `json:"id"`
		Error   *struct {
			Code *int `json:"code"`
		} `json:"error"`
		Result *struct {
			IsError bool                       `json:"isError"`
			Holds   map[string]json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	if json.Unmarshal(answer, &out) != nil || out.Version != "2.0" || (out.Error == nil) == (out.Result == nil) {
		return nil, errUnfit
	}
	if out.Error != nil {
		if out.Error.Code == nil || out.ID != nil && *out.ID != 1 {
			return nil, errUnfit
		}
		return nil, errNoHolds
	}
	if out.ID == nil || *out.ID != 1 {
		return nil, errUnfit
	}
	if out.Result.IsError {
		return nil, errNoHolds
	}
	for _, k := range []string{"as_of", "complete", "hold_label", "holds"} {
		if v := out.Result.Holds[k]; v == nil || string(v) == "null" {
			return nil, errUnfit
		}
	}
	raw, err := json.Marshal(out.Result.Holds)
	var holds Holds
	if err != nil || json.Unmarshal(raw, &holds) != nil {
		return nil, errUnfit
	}
	return &holds, nil
}
