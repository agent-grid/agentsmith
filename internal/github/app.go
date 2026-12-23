package github

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// User is the identity behind a user access token.
type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// Installation is one app installation the user token can see.
type Installation struct {
	ID          int64             `json:"id"`
	SuspendedAt *string           `json:"suspended_at"`
	AppSlug     string            `json:"app_slug"`
	Permissions map[string]string `json:"permissions"`
}

// InstalledRepo is a repo of an installation. Only these fields are decoded.
type InstalledRepo struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
	Private  bool   `json:"private"`
}

// User returns the authenticated user (GET /user).
func (c *Client) User(ctx context.Context) (User, error) {
	var out User
	_, err := c.request(ctx, "GET", c.path("/user", ""), &out)
	if err == nil && (out.ID <= 0 || out.Login == "" || len(out.Login) > 64) {
		err = ErrDecode
	}
	return out, err
}

// Installations lists the app installations the user token can access, at
// most maxPages pages. A cap hit is ErrPagination.
func (c *Client) Installations(ctx context.Context, maxPages int) ([]Installation, error) {
	return capped(ctx, c, c.path("/user/installations", "per_page=100"), maxPages, func(body struct {
		Items []Installation `json:"installations"`
		Total *int           `json:"total_count"`
	}) ([]Installation, *int) {
		return body.Items, body.Total
	}, func(i Installation) int64 { return i.ID })
}

// InstallationRepos lists the repos of one installation the user can access.
func (c *Client) InstallationRepos(ctx context.Context, installationID int64, maxPages int) ([]InstalledRepo, error) {
	if installationID <= 0 {
		return nil, errors.New("invalid installation id")
	}
	return capped(ctx, c, c.path(fmt.Sprintf("/user/installations/%d/repositories", installationID), "per_page=100"), maxPages, func(body struct {
		Items []InstalledRepo `json:"repositories"`
		Total *int            `json:"total_count"`
	}) ([]InstalledRepo, *int) {
		return body.Items, body.Total
	}, func(r InstalledRepo) int64 { return r.ID })
}

// CheckInstallation asks GitHub for something only an installation token may
// read: how many repositories the token covers. An error says whether GitHub
// accepts the token.
func (c *Client) CheckInstallation(ctx context.Context) (int, error) {
	var out struct {
		Total int `json:"total_count"`
	}
	_, err := c.request(ctx, "GET", c.path("/installation/repositories", "per_page=1"), &out)
	return out.Total, err
}

func (c *Client) path(p, query string) *url.URL {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + p
	u.RawPath = ""
	u.RawQuery = query
	return &u
}

// capped is pages with a page limit: it stops with ErrPagination instead of
// following more than maxPages links.
func capped[T, B any](ctx context.Context, c *Client, u *url.URL, maxPages int, items func(B) ([]T, *int), id func(T) int64) ([]T, error) {
	n := 0
	inner := c.BeforeRequest
	defer func() { c.BeforeRequest = inner }()
	c.BeforeRequest = func(ctx context.Context, path string) error {
		if n++; n > maxPages {
			return ErrPagination
		}
		if inner != nil {
			return inner(ctx, path)
		}
		return nil
	}
	return pages(ctx, c, u, false, items, id)
}
