package server

import (
	"strings"
	"sync"
	"time"
)

// premint is a runner registration token minted when a join token was
// created with a one-time runner token (SPEC §4). It lives in memory only,
// until the join token's machine enrolls or either one expires; a restart
// drops it, and enroll then mints with the stored credential as before.
type premint struct {
	token       string
	expires     time.Time
	repo        string
	joinExpires time.Time
}

type premintStore struct {
	mu sync.Mutex
	m  map[int64]premint
}

func (p *premintStore) put(joinID int64, v premint, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[int64]premint{}
	}
	for id, x := range p.m {
		if !now.Before(x.expires) || !now.Before(x.joinExpires) {
			delete(p.m, id)
		}
	}
	p.m[joinID] = v
}

// drop forgets the registration token held for join token joinID.
func (p *premintStore) drop(joinID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.m, joinID)
}

// take returns, once, the registration token minted for join token joinID,
// when it is for repo and still valid.
func (p *premintStore) take(joinID int64, repo string, now time.Time) (string, time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.m[joinID]
	if !ok {
		return "", time.Time{}, false
	}
	delete(p.m, joinID)
	if !strings.EqualFold(v.repo, repo) || !now.Add(time.Minute).Before(v.expires) {
		return "", time.Time{}, false
	}
	return v.token, v.expires, true
}
