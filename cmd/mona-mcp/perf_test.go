package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Real-dependency tests for the response cache, the direct count call, keyword
// routing and the per-request timeout. Network tests hit the live MoNA API and
// are skipped under -short; failure tests use a real closed local port and a
// real local socket that accepts and never answers.

const caffeineFilter = "compound.names.name:'caffeine'"

func liveClient(t *testing.T) *MonaClient {
	t.Helper()
	if testing.Short() {
		t.Skip("talks to mona.fiehnlab.ucdavis.edu")
	}
	return NewMonaClient()
}

func TestRespCacheTTLExpiry(t *testing.T) {
	c := newRespCache(60*time.Millisecond, 10, 1<<20)
	c.put("k", []byte("v"))
	if b, ok := c.get("k"); !ok || string(b) != "v" {
		t.Fatalf("fresh entry missing: %q %v", b, ok)
	}
	time.Sleep(100 * time.Millisecond)
	if _, ok := c.get("k"); ok {
		t.Fatal("entry served after its TTL")
	}
	if c.len() != 0 {
		t.Fatalf("expired entry not evicted, len=%d", c.len())
	}
}

func TestRespCacheBoundsEntriesAndBytes(t *testing.T) {
	c := newRespCache(time.Minute, 3, 1<<20)
	for i := 0; i < 5; i++ {
		c.put(fmt.Sprint(i), []byte("x"))
		if i == 2 {
			c.get("0") // 0 becomes most recently used
		}
	}
	if c.len() != 3 {
		t.Fatalf("len = %d, want 3", c.len())
	}
	// 0 was touched before 3 and 4 arrived, so 1 and 2 are the LRU victims.
	if _, ok := c.get("0"); !ok {
		t.Error("recently used entry 0 was evicted")
	}
	for _, k := range []string{"1", "2"} {
		if _, ok := c.get(k); ok {
			t.Errorf("least recently used entry %s should have been evicted", k)
		}
	}

	b := newRespCache(time.Minute, 100, 80) // maxEntryBytes = 10
	b.put("big", make([]byte, 11))
	if b.len() != 0 {
		t.Error("an oversized body must not be cached")
	}
	for i := 0; i < 20; i++ {
		b.put(fmt.Sprint(i), make([]byte, 10))
	}
	if b.bytes > 80 {
		t.Errorf("cache holds %d bytes, limit 80", b.bytes)
	}
}

func TestRespCacheConcurrentUse(t *testing.T) {
	c := newRespCache(time.Minute, 50, 1<<20)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				k := fmt.Sprint((g*7 + i) % 80)
				c.put(k, []byte(k))
				c.get(k)
			}
		}(g)
	}
	wg.Wait()
	if c.len() > 50 {
		t.Fatalf("len %d exceeds bound", c.len())
	}
}

func TestSecondIdenticalSearchServedFromCache(t *testing.T) {
	c := liveClient(t)
	ctx := context.Background()
	first, err := c.SearchSpectra(ctx, caffeineFilter, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	second, err := c.SearchSpectra(ctx, caffeineFilter, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Errorf("second identical search took %s, want <50ms", d)
	}
	if len(first) == 0 || len(first) != len(second) {
		t.Errorf("results differ: %d vs %d", len(first), len(second))
	}
	if f := c.cache.fetches.Load(); f != 1 {
		t.Errorf("upstream fetches = %d, want 1", f)
	}
}

func TestConcurrentIdenticalSearchesCoalesce(t *testing.T) {
	c := liveClient(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.SearchSpectra(context.Background(), "compound.names.name:'glucose'", 0, 5); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if f := c.cache.fetches.Load(); f != 1 {
		t.Errorf("8 concurrent identical searches made %d upstream fetches, want 1", f)
	}
}

func TestSearchCountMatchesSearchResultsAgainstRealMoNA(t *testing.T) {
	c := liveClient(t)
	ctx := context.Background()
	for _, q := range []string{caffeineFilter, "compound.names.name:'zzznotacompound'"} {
		n, capped, err := c.SearchCount(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		results, err := c.SearchSpectra(ctx, q, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if capped || n != int64(len(results)) {
			t.Errorf("%s: count=%d capped=%v, search returned %d", q, n, capped, len(results))
		}
	}
	// The count must be one request, not a page walk: the repeat is a cache hit.
	before := c.cache.fetches.Load()
	if _, _, err := c.SearchCount(ctx, caffeineFilter); err != nil {
		t.Fatal(err)
	}
	if c.cache.fetches.Load() != before {
		t.Error("repeated count went upstream again")
	}
}

func TestPlainTextUsesKeywordEndpointAgainstRealMoNA(t *testing.T) {
	c := liveClient(t)
	got, err := c.SearchSpectra(context.Background(), "caffeine", 0, 5)
	if err != nil {
		t.Fatalf("plain-text search failed: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("keyword search for caffeine returned nothing")
	}
	found := false
	for _, s := range got {
		for _, comp := range s.Compound {
			for _, n := range comp.Names {
				found = found || strings.EqualFold(n.Name, "caffeine")
			}
		}
	}
	if !found {
		t.Error("no caffeine-named compound in keyword results")
	}
	for q, want := range map[string]bool{"caffeine": true, "RYYVLZVUVIJVGH-UHFFFAOYSA-N": true, caffeineFilter: false, "": false, "a and b": true, "x=y": false} {
		if isPlainText(q) != want {
			t.Errorf("isPlainText(%q) = %v, want %v", q, !want, want)
		}
	}
}

func TestClosedPortFailsFastAndIsNotCached(t *testing.T) {
	c := closedPortClient(t)
	c.cache = newRespCache(time.Minute, 10, 1<<20)
	start := time.Now()
	for i := 0; i < 2; i++ {
		if _, err := c.SearchSpectra(context.Background(), caffeineFilter, 0, 1); err == nil {
			t.Fatal("expected a connection error")
		}
	}
	if c.cache.len() != 0 {
		t.Error("a failed request was cached")
	}
	if c.cache.fetches.Load() != 2 {
		t.Errorf("fetches = %d, want 2 (failures are retried, not cached)", c.cache.fetches.Load())
	}
	if time.Since(start) > 3*time.Second {
		t.Error("closed port should fail immediately")
	}
}

// blackHole is a real TCP listener that accepts connections and never answers,
// the way a MoNA query stuck on an unindexed scan behaves.
func blackHole(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			cn, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, cn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		for _, cn := range conns {
			cn.Close()
		}
		mu.Unlock()
	})
	return "http://" + l.Addr().String()
}

func TestSlowUpstreamTimesOutWithActionableErrorAndNoLeakedGoroutines(t *testing.T) {
	base := blackHole(t)
	// No client-level Timeout: only the per-request bound can end the call.
	c := &MonaClient{baseURL: base, httpClient: &http.Client{}, timeout: 300 * time.Millisecond,
		cache: newRespCache(time.Minute, 10, 1<<20)}

	runtime.GC()
	before := runtime.NumGoroutine()
	start := time.Now()
	_, err := c.SearchSpectra(context.Background(), "compound.inchiKey:'RYYVLZVUVIJVGH-UHFFFAOYSA-N'", 0, 1)
	elapsed := time.Since(start)

	var te *timeoutError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want *timeoutError", err)
	}
	for _, hint := range []string{"compound.names.name", "SPLASH"} {
		if !strings.Contains(err.Error(), hint) {
			t.Errorf("error does not suggest %q: %v", hint, err)
		}
	}
	if elapsed > 2*time.Second {
		t.Errorf("took %s, want ~300ms", elapsed)
	}
	if c.cache.len() != 0 {
		t.Error("a timeout was cached")
	}

	// Count must not fall back to a second slow walk after a timeout.
	start = time.Now()
	if _, _, err := c.SearchCount(context.Background(), "compound.inchiKey:'X'"); !errors.As(err, &te) {
		t.Fatalf("count err = %v, want *timeoutError", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("count after timeout retried via the walk")
	}

	// Cache-less path too.
	c.cache = nil
	if _, err := c.GetSpectrum(context.Background(), "x"); !errors.As(err, &te) {
		t.Fatalf("uncached err = %v, want *timeoutError", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	// Idle HTTP connection goroutines may linger; the fetch goroutines must not.
	if g := runtime.NumGoroutine(); g > before+4 {
		t.Errorf("goroutines grew from %d to %d after timeouts", before, g)
	}
}

func TestCallerCancelDoesNotBlock(t *testing.T) {
	base := blackHole(t)
	c := &MonaClient{baseURL: base, httpClient: &http.Client{}, timeout: 5 * time.Second,
		cache: newRespCache(time.Minute, 10, 1<<20)}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.ListSpectra(ctx, 0, 1); err == nil {
		t.Fatal("expected error")
	}
	if time.Since(start) > time.Second {
		t.Error("caller was held past its own context")
	}
}
