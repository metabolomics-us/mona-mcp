package main

import (
	"context"
	"log"
	"sync"
	"time"
)

// totalCache holds the library total that /healthz reports, refreshed in the
// background instead of on every request.
//
// WHY: the only upstream question healthz can ask is the whole-library count
// (/rest/spectra/search/count?query=), which took 2.3–7.1 s on 2026-12-09. The
// portal's status generator probes every server once a minute with a 4 s
// timeout, so a healthy mona-mcp in front of a healthy MoNA was shown as DOWN
// whenever that count ran long — and every probe made MoNA count 3.6M spectra
// again. Now the count runs once per refresh interval, healthz answers from
// memory in microseconds, and it still turns "degraded" when MoNA really stops
// answering: on a failed refresh, or when the last success is older than maxAge.
type totalCache struct {
	fetch    func(context.Context) (int64, error)
	interval time.Duration // between background refreshes
	retry    time.Duration // before the first retry of a failed refresh; doubles up to interval
	timeout  time.Duration // per refresh attempt
	maxAge   time.Duration // a success older than this no longer counts as healthy

	mu        sync.RWMutex
	count     int64
	okAt      time.Time // last successful refresh; zero until the first one
	lastErr   error     // error of the most recent attempt, nil if it succeeded
	attempted bool
}

type totalSnapshot struct {
	Count     int64
	OKAt      time.Time
	Err       error
	Attempted bool
}

func newTotalCache(fetch func(context.Context) (int64, error), interval time.Duration) *totalCache {
	return &totalCache{
		fetch:    fetch,
		interval: interval,
		retry:    min(15*time.Second, interval),
		timeout:  60 * time.Second,
		maxAge:   3 * interval,
	}
}

// refresh asks the upstream once and records the outcome.
func (c *totalCache) refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	n, err := c.fetch(ctx)
	now := time.Now()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempted = true
	c.lastErr = err
	if err == nil {
		c.count = n
		c.okAt = now
	} else {
		log.Printf("healthz: upstream total refresh failed: %v", err)
	}
}

// run refreshes immediately and then every interval until ctx ends. After a
// failure it retries sooner, so one lost request does not leave /healthz
// degraded for a whole interval.
func (c *totalCache) run(ctx context.Context) {
	wait := c.retry
	for {
		c.refresh(ctx)
		next := c.interval
		if c.snapshot().Err != nil {
			next = wait
			wait = min(2*wait, c.interval)
		} else {
			wait = c.retry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(next):
		}
	}
}

func (c *totalCache) snapshot() totalSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return totalSnapshot{Count: c.count, OKAt: c.okAt, Err: c.lastErr, Attempted: c.attempted}
}

// healthy is true when the last attempt succeeded and that success is recent.
func (s totalSnapshot) healthy(now time.Time, maxAge time.Duration) bool {
	return s.Err == nil && !s.OKAt.IsZero() && now.Sub(s.OKAt) <= maxAge
}
