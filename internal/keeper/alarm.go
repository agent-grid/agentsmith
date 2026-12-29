package keeper

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// pingEvery is the least time between two pings.
const pingEvery = time.Minute

// alarm is a watcher outside: it is told that all is well, and raises the
// alarm by itself when that stops. So a dead keeper, host or network is seen
// too. The address is as good as a password, so it sits in a file of mode 0600
// and in no error.
type alarm struct {
	file string
	http *http.Client
	last time.Time
}

func (a *alarm) address() (string, error) {
	raw, err := cliutil.ReadSecretFile(a.file, 2048)
	if err != nil {
		return "", errors.New("the address of the outside alarm can't be read")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.ContainsAny(raw, " \t\r\n") {
		return "", errors.New("the address of the outside alarm is not an https address")
	}
	return raw, nil
}

// ping says that all is well. Only a complete good round may call it.
func (a *alarm) ping(ctx context.Context, now time.Time) error {
	if !a.last.IsZero() && now.Sub(a.last) < pingEvery {
		return nil
	}
	address, err := a.address()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return errors.New("no request for the outside alarm")
	}
	status, _, _, err := fetch(a.http, req)
	if err != nil {
		return errors.New("the outside alarm did not answer")
	}
	if status < 200 || status > 299 {
		return statusError{"the outside alarm", status}
	}
	a.last = now
	return nil
}
