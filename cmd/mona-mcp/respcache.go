package main

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// respCache is a small in-memory cache of successful upstream GET responses,
// keyed by full URL, with three properties:
//
//   - bounded: at most maxEntries entries AND maxBytes of body bytes, evicting
//     least-recently-used first; a single body larger than maxEntryBytes is
//     never stored, so one "include_full_data" page cannot flush the cache.
//   - expiring: an entry older than ttl is a miss.
//   - coalescing: concurrent identical misses share ONE upstream request. The
//     shared request runs under its own deadline, detached from any single
//     caller's context, so one impatient caller cannot cancel the request the
//     others are waiting on; each caller still returns as soon as its own
//     context ends. The upstream goroutine always ends at that deadline, so a
//     timed-out request never leaves a goroutine blocked.
//
// Only the bytes of 200 responses are stored; errors are never cached.
type respCache struct {
	ttl           time.Duration
	maxEntries    int
	maxBytes      int
	maxEntryBytes int

	mu      sync.Mutex
	entries map[string]*list.Element // key -> element holding *cacheEntry
	order   *list.List               // front = most recently used
	bytes   int
	flights map[string]*flight

	hits, misses, fetches atomic.Int64
}

type cacheEntry struct {
	key     string
	body    []byte
	expires time.Time
}

type flight struct {
	done chan struct{}
	body []byte
	err  error
}

func newRespCache(ttl time.Duration, maxEntries, maxBytes int) *respCache {
	return &respCache{
		ttl:           ttl,
		maxEntries:    maxEntries,
		maxBytes:      maxBytes,
		maxEntryBytes: maxBytes / 8,
		entries:       make(map[string]*list.Element),
		order:         list.New(),
		flights:       make(map[string]*flight),
	}
}

// get returns a fresh cached body.
func (c *respCache) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	e := el.Value.(*cacheEntry)
	if time.Now().After(e.expires) {
		c.removeLocked(el)
		return nil, false
	}
	c.order.MoveToFront(el)
	return e.body, true
}

func (c *respCache) put(key string, body []byte) {
	if len(body) > c.maxEntryBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.removeLocked(el)
	}
	c.entries[key] = c.order.PushFront(&cacheEntry{key: key, body: body, expires: time.Now().Add(c.ttl)})
	c.bytes += len(body)
	for c.order.Len() > c.maxEntries || c.bytes > c.maxBytes {
		c.removeLocked(c.order.Back())
	}
}

func (c *respCache) removeLocked(el *list.Element) {
	e := c.order.Remove(el).(*cacheEntry)
	delete(c.entries, e.key)
	c.bytes -= len(e.body)
}

func (c *respCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// do returns the cached body for key, or runs fetch (once, however many callers
// ask concurrently) and caches its result when it succeeds. fetch receives a
// context that is independent of the callers' and must honour it.
func (c *respCache) do(ctx context.Context, key string, timeout time.Duration,
	fetch func(context.Context) ([]byte, error)) ([]byte, error) {
	if body, ok := c.get(key); ok {
		c.hits.Add(1)
		return body, nil
	}

	c.mu.Lock()
	f, running := c.flights[key]
	if !running {
		f = &flight{done: make(chan struct{})}
		c.flights[key] = f
	}
	c.mu.Unlock()
	c.misses.Add(1)

	if !running {
		c.fetches.Add(1)
		go func() {
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
			defer cancel()
			f.body, f.err = fetch(fctx)
			if f.err == nil {
				c.put(key, f.body)
			}
			c.mu.Lock()
			delete(c.flights, key)
			c.mu.Unlock()
			close(f.done)
		}()
	}

	select {
	case <-f.done:
		return f.body, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
