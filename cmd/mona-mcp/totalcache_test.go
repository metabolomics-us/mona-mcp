package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// closedPortClient is a real MonaClient aimed at a local port nothing listens
// on, so its requests fail the way an unreachable MoNA does.
func closedPortClient(t *testing.T) *MonaClient {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return &MonaClient{baseURL: "http://" + addr, httpClient: &http.Client{Timeout: 2 * time.Second}}
}

func getHealthz(t *testing.T, cache *totalCache) (int, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	healthz(cache, "test")(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("healthz body is not JSON: %v (%q)", err, rec.Body.String())
	}
	return rec.Code, body
}

func TestHealthzBeforeFirstRefreshIsDegraded(t *testing.T) {
	cache := newTotalCache(NewMonaClient().TotalSpectra, time.Minute)
	code, body := getHealthz(t, cache)
	if code != http.StatusServiceUnavailable || body["status"] != "degraded" {
		t.Fatalf("before any refresh: got %d %v, want 503 degraded", code, body)
	}
}

func TestHealthzAnswersFromCacheAgainstRealMoNA(t *testing.T) {
	if testing.Short() {
		t.Skip("talks to mona.fiehnlab.ucdavis.edu")
	}
	cache := newTotalCache(NewMonaClient().TotalSpectra, time.Minute)
	cache.refresh(context.Background())
	if s := cache.snapshot(); s.Err != nil {
		t.Fatalf("real MoNA refresh failed: %v", s.Err)
	}

	start := time.Now()
	code, body := getHealthz(t, cache)
	elapsed := time.Since(start)
	if code != http.StatusOK || body["status"] != "ok" {
		t.Fatalf("got %d %v, want 200 ok", code, body)
	}
	if n, _ := body["total_spectra"].(float64); n < 1_000_000 {
		t.Errorf("total_spectra = %v, want the real library size (millions)", body["total_spectra"])
	}
	if body["checked_at"] == nil {
		t.Error("healthz must say when the total was checked")
	}
	// The whole point: no upstream call on the request path.
	if elapsed > 50*time.Millisecond {
		t.Errorf("healthz took %v; it must answer from memory", elapsed)
	}
}

func TestHealthzReportsAFailedRefresh(t *testing.T) {
	cache := newTotalCache(closedPortClient(t).TotalSpectra, time.Minute)
	cache.refresh(context.Background())
	code, body := getHealthz(t, cache)
	if code != http.StatusServiceUnavailable || body["status"] != "degraded" || body["error"] == nil {
		t.Fatalf("after a failed refresh: got %d %v, want 503 degraded with error", code, body)
	}
}

func TestHealthzKeepsLastTotalButTurnsDegradedWhenStale(t *testing.T) {
	cache := newTotalCache(closedPortClient(t).TotalSpectra, time.Minute)
	// A success long ago, with nothing since: the count is still reported for
	// context, but the server must not claim MoNA is healthy.
	cache.mu.Lock()
	cache.count, cache.okAt, cache.attempted = 3605031, time.Now().Add(-time.Hour), true
	cache.mu.Unlock()

	code, body := getHealthz(t, cache)
	if code != http.StatusServiceUnavailable || body["status"] != "degraded" {
		t.Fatalf("stale success: got %d %v, want 503 degraded", code, body)
	}
	if body["total_spectra"] != float64(3605031) {
		t.Errorf("stale total should still be shown, got %v", body["total_spectra"])
	}
}

func TestRunRefreshesImmediately(t *testing.T) {
	cache := newTotalCache(closedPortClient(t).TotalSpectra, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cache.run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for !cache.snapshot().Attempted {
		if time.Now().After(deadline) {
			t.Fatal("run did not refresh at start-up")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunRetriesAFailedRefreshBeforeTheNextInterval(t *testing.T) {
	calls := 0
	cache := newTotalCache(func(context.Context) (int64, error) {
		calls++ // only run's goroutine calls this
		if calls < 4 {
			return 0, errors.New("lookup failed")
		}
		return 7, nil
	}, time.Hour)
	cache.retry = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cache.run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for !cache.snapshot().healthy(time.Now(), cache.maxAge) {
		if time.Now().After(deadline) {
			t.Fatal("still degraded; the failed refresh was not retried")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestServiceInfoUsesTheCachedTotalOnlyWhileItIsHealthy(t *testing.T) {
	client := closedPortClient(t) // any upstream call fails
	cache := newTotalCache(func(context.Context) (int64, error) { return 42, nil }, time.Minute)
	tools := &Tools{client: client, totals: cache}
	if _, err := tools.total(context.Background()); err == nil {
		t.Fatal("with no cached total, MoNA must be asked")
	}
	cache.refresh(context.Background())
	if n, err := tools.total(context.Background()); err != nil || n != 42 {
		t.Fatalf("total = %d, %v; want the cached 42", n, err)
	}
}
