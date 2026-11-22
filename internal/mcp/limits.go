package mcp

import (
	"net/netip"
	"sync"
	"time"
)

// Limits (SPEC.md §5.5), all in memory.
const (
	AuthFailMax      = 10              // failed authentications per address…
	AuthFailWindow   = 5 * time.Minute // …in this window…
	AuthBlockFor     = 5 * time.Minute // …block the address this long
	CallsPerMinute   = 60              // tool calls per token, refilled evenly
	CallBurst        = 20              // the bucket's size
	InflightPerToken = 4
	InflightTotal    = 16
	// HeavyTotal caps analytics tools (benchmarks, capacity, flaky jobs,
	// queue times) across all tokens: they scan many rows.
	HeavyTotal = 4
)

// Limits holds every MCP limiter. The zero value is not usable; use
// NewLimits.
type Limits struct {
	mu       sync.Mutex
	fails    map[string]*failState
	buckets  map[string]*bucket
	inflight map[string]int
	total    int
	heavy    chan struct{}
}

type failState struct {
	at           []time.Time // failures in the window, oldest first
	blockedUntil time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

// NewLimits returns empty limiters.
func NewLimits() *Limits {
	return &Limits{
		fails:    map[string]*failState{},
		buckets:  map[string]*bucket{},
		inflight: map[string]int{},
		heavy:    make(chan struct{}, HeavyTotal),
	}
}

// AddrKey is the key failures are counted under: the IPv4 address, or the
// IPv6 /64, so one host cannot rotate through its own prefix.
func AddrKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	p, err := a.WithZone("").Prefix(64)
	if err != nil {
		return a.String()
	}
	return p.String()
}

// AuthBlocked reports whether key may not try to authenticate now. It is
// checked before any token lookup. Only failures count: a client with a good
// token is never slowed by this limiter.
func (l *Limits) AuthBlocked(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.fails[key]
	if st == nil {
		return false, 0
	}
	if now.Before(st.blockedUntil) {
		return true, st.blockedUntil.Sub(now)
	}
	l.prune(key, st, now)
	return false, 0
}

// AuthFailed records a failed authentication from key.
func (l *Limits) AuthFailed(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.fails[key]
	if st == nil {
		st = &failState{}
		l.fails[key] = st
	}
	l.prune(key, st, now)
	if l.fails[key] == nil {
		l.fails[key] = st
	}
	st.at = append(st.at, now)
	if len(st.at) >= AuthFailMax {
		st.blockedUntil = now.Add(AuthBlockFor)
		st.at = nil
	}
}

// prune drops failures outside the window; the caller holds mu.
func (l *Limits) prune(key string, st *failState, now time.Time) {
	i := 0
	for i < len(st.at) && now.Sub(st.at[i]) >= AuthFailWindow {
		i++
	}
	st.at = st.at[i:]
	if len(st.at) == 0 && !now.Before(st.blockedUntil) {
		delete(l.fails, key)
	}
}

// AllowCall takes one tool call from the token's bucket.
func (l *Limits) AllowCall(tokenID string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[tokenID]
	if b == nil {
		b = &bucket{tokens: CallBurst, at: now}
		l.buckets[tokenID] = b
	}
	rate := float64(CallsPerMinute) / 60 // per second
	if el := now.Sub(b.at).Seconds(); el > 0 {
		b.tokens = min(CallBurst, b.tokens+el*rate)
	}
	b.at = now
	if b.tokens < 1 {
		return false, time.Duration((1 - b.tokens) / rate * float64(time.Second))
	}
	b.tokens--
	return true, 0
}

// Acquire reserves one request in flight for the token; call release once.
func (l *Limits) Acquire(tokenID string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= InflightTotal || l.inflight[tokenID] >= InflightPerToken {
		return nil, false
	}
	l.total++
	l.inflight[tokenID]++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.total--
			if l.inflight[tokenID]--; l.inflight[tokenID] <= 0 {
				delete(l.inflight, tokenID)
			}
		})
	}, true
}

// AcquireHeavy reserves one of the HeavyTotal analytics slots without
// waiting.
func (l *Limits) AcquireHeavy() (release func(), ok bool) {
	select {
	case l.heavy <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-l.heavy }) }, true
	default:
		return nil, false
	}
}

// Sweep forgets idle state (called by the server's janitor).
func (l *Limits) Sweep(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, st := range l.fails {
		l.prune(k, st, now)
	}
	for k, b := range l.buckets {
		if now.Sub(b.at) > time.Minute {
			delete(l.buckets, k)
		}
	}
}
