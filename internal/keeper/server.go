package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// holdReader asks the dashboard for its holds with a read-only API token.
type holdReader struct {
	url       *url.URL
	tokenFile string
	http      *http.Client
}

// read is one answer of the MCP tool scaler_holds. Whether it may be acted on
// is for Holds.usable to say.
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
	var out struct {
		ID     int             `json:"id"`
		Error  json.RawMessage `json:"error"`
		Result struct {
			IsError bool   `json:"isError"`
			Holds   *Holds `json:"structuredContent"`
		} `json:"result"`
	}
	if json.Unmarshal(answer, &out) != nil || out.ID != 1 || out.Error != nil || out.Result.IsError ||
		out.Result.Holds == nil || out.Result.Holds.Holds == nil {
		return nil, errors.New("the dashboard gave no list of holds")
	}
	return out.Result.Holds, nil
}
