package serverupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/agent-grid/agentsmith/internal/version"
)

// The repository is fixed here. There is no setting for it: who could change
// it could only offer releases without our signature, but could also hide ours.
const (
	releasesURL = "https://api.github.com/repos/agent-grid/agentsmith/releases?per_page=100"
	downloadURL = "https://github.com/agent-grid/agentsmith/releases/download/"
	maxList     = 16 << 20
)

type github struct{ client *http.Client }

// GitHub is the releases of this program's repository, read without a login.
func GitHub(rt http.RoundTripper) Source {
	return github{&http.Client{
		Transport: rt,
		Timeout:   15 * time.Minute,
		// A download leads to GitHub's storage. What comes is checked by its
		// signature, so only the way must stay closed.
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if r.URL.Scheme != "https" || len(via) > 5 {
				return errors.New("the redirect is not followed")
			}
			return nil
		},
	}}
}

func (g github) get(ctx context.Context, address string) (io.ReadCloser, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "agentsmith-server-update")
	resp, err := g.client.Do(r)
	if err != nil {
		return nil, errors.New("GitHub could not be reached")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func (g github) List(ctx context.Context) ([]string, error) {
	body, err := g.get(ctx, releasesURL)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var all []struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		PreRelease bool   `json:"prerelease"`
	}
	data, err := readLimited(body, maxList)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, errors.New("the list of releases can't be read")
	}
	var out []string
	for _, r := range all {
		if !r.Draft && !r.PreRelease && version.Release(r.Tag) {
			out = append(out, r.Tag)
		}
	}
	return out, nil
}

func (g github) Open(ctx context.Context, v, file string) (io.ReadCloser, error) {
	if !version.Release(v) {
		return nil, errors.New("that is not a release")
	}
	return g.get(ctx, downloadURL+url.PathEscape(v)+"/"+url.PathEscape(file))
}

// readLimited reads all of r, or fails when it is longer than limit.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, errors.New("the download broke off")
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("the download is larger than %d bytes", limit)
	}
	return data, nil
}
