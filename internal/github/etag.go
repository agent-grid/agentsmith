package github

import (
	"bytes"
	"container/list"
	"sync"
)

// ETagCache keeps, per credential budget key and URL, the ETag and body of
// the last 200 answer, so a later GET can send If-None-Match and reuse the
// body on 304. It lives in memory only and is bounded by total body bytes,
// evicting the least recently used entry first. A response is never served
// under another budget key; an app connection's key spans its token
// refreshes, and GitHub checks If-None-Match against the token that sends
// it. The server clears it when a credential is replaced or removed.
type ETagCache struct {
	mu       sync.Mutex
	maxBytes int
	bytes    int
	order    *list.List // front = most recently used
	entries  map[string]*list.Element
}

type etagEntry struct {
	key, etag, next string
	body            []byte
}

func NewETagCache(maxBytes int) *ETagCache {
	return &ETagCache{maxBytes: maxBytes, order: list.New(), entries: make(map[string]*list.Element)}
}

func (c *ETagCache) get(key string) (etagEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return etagEntry{}, false
	}
	c.order.MoveToFront(el)
	return *el.Value.(*etagEntry), true
}

func (c *ETagCache) put(e etagEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remove(e.key)
	if len(e.body) > c.maxBytes {
		return
	}
	c.entries[e.key] = c.order.PushFront(&e)
	c.bytes += len(e.body)
	for c.bytes > c.maxBytes {
		c.remove(c.order.Back().Value.(*etagEntry).key)
	}
}

func (c *ETagCache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remove(key)
}

func (c *ETagCache) remove(key string) {
	if el, ok := c.entries[key]; ok {
		c.bytes -= len(el.Value.(*etagEntry).body)
		c.order.Remove(el)
		delete(c.entries, key)
	}
}

// Clone returns an independent cache with the same entries and eviction order.
// Only tests use it, to start several servers from one synced state.
func (c *ETagCache) Clone() *ETagCache {
	c.mu.Lock()
	defer c.mu.Unlock()
	clone := NewETagCache(c.maxBytes)
	for el := c.order.Back(); el != nil; el = el.Prev() {
		entry := *el.Value.(*etagEntry)
		entry.body = bytes.Clone(entry.body)
		clone.put(entry)
	}
	return clone
}

// Clear drops every cached response.
func (c *ETagCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bytes, c.order, c.entries = 0, list.New(), make(map[string]*list.Element)
}

// Len reports the number of cached responses.
func (c *ETagCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
