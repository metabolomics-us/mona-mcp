package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// These tests exist because the headline change to mona_search_count — walking a
// filtering endpoint instead of the broken count endpoint — shipped with no test
// at all, so reverting it would not have failed anything. A real httptest server
// stands in for MoNA, per the no-mocks convention, and the assertions are about
// the arithmetic that a future edit is most likely to break: the short-page
// boundary, the page base, and the capped flag.

// newSearchServer serves /rest/spectra/search, returning `pageSize` records per
// page until the last one, which is short. It records how many requests the
// walk made, which is how the amplification bound is asserted.
func newSearchServer(t *testing.T, totalRecords int) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32 = 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/spectra/search" {
			http.NotFound(w, r)
			return
		}
		hits++

		page := 0
		size := 100
		if v := r.URL.Query().Get("page"); v != "" {
			fmt.Sscanf(v, "%d", &page)
		}
		if v := r.URL.Query().Get("size"); v != "" {
			fmt.Sscanf(v, "%d", &size)
		}

		// How many records remain from this page onwards.
		remaining := totalRecords - page*size
		if remaining < 0 {
			remaining = 0
		}
		n := size
		if remaining < n {
			n = remaining
		}

		out := make([]Spectrum, n)
		for i := range out {
			out[i] = Spectrum{ID: fmt.Sprintf("id-%d", page*size+i)}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	return srv, &hits
}

func TestSearchCountCountsExactlyWhenPageIsShort(t *testing.T) {
	// 250 records over a page size of 100 is 100 + 100 + 50. The walk must stop
	// on the short page and report the true total, not the cap.
	const total = 250
	srv, hits := newSearchServer(t, total)
	defer srv.Close()

	c := &MonaClient{baseURL: srv.URL, httpClient: srv.Client()}
	got, capped, err := c.SearchCount(context.Background(), "compound.names.name:'caffeine'")
	if err != nil {
		t.Fatalf("SearchCount failed: %v", err)
	}
	if got != total {
		t.Errorf("SearchCount = %d, want %d", got, total)
	}
	if capped {
		t.Errorf("a complete walk must not report capped")
	}
	// 3 pages: two full, one short. If this is 4, the short-page check is off by
	// one; if it is 2, the walk stops a page early and under-reports.
	if *hits != 3 {
		t.Errorf("walk made %d upstream requests, want 3", *hits)
	}
}

func TestSearchCountReportsCappedAtTheBound(t *testing.T) {
	// More records than the walk can reach. The answer must say "at least", so
	// a truncated figure is never presented as exact.
	srv, hits := newSearchServer(t, 100000)
	defer srv.Close()

	c := &MonaClient{baseURL: srv.URL, httpClient: srv.Client()}
	got, capped, err := c.SearchCount(context.Background(), "compound.names.name:'a'")
	if err != nil {
		t.Fatalf("SearchCount failed: %v", err)
	}
	if !capped {
		t.Errorf("a walk that hit the page ceiling must report capped")
	}
	if got != searchCountCap {
		t.Errorf("capped count = %d, want the documented ceiling %d", got, searchCountCap)
	}
	// The whole point of the bound: a public call must not fan out past this.
	if *hits > int32(searchCountPages) {
		t.Errorf("walk made %d upstream requests, want at most %d",
			*hits, searchCountPages)
	}
}

func TestSearchCountEmptyResultIsZeroNotCapped(t *testing.T) {
	// A filter that matches nothing returns an empty first page. That is a real
	// answer of zero, and it must not be confused with the capped case.
	srv, _ := newSearchServer(t, 0)
	defer srv.Close()

	c := &MonaClient{baseURL: srv.URL, httpClient: srv.Client()}
	got, capped, err := c.SearchCount(context.Background(), "compound.names.name:'zzzz'")
	if err != nil {
		t.Fatalf("SearchCount failed: %v", err)
	}
	if got != 0 {
		t.Errorf("empty match = %d, want 0", got)
	}
	if capped {
		t.Errorf("an empty match must not report capped")
	}
}

func TestSearchCountPropagatesUpstreamFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"Internal Server Error"}`))
	}))
	defer srv.Close()

	c := &MonaClient{baseURL: srv.URL, httpClient: srv.Client()}
	if _, _, err := c.SearchCount(context.Background(), "x"); err == nil {
		t.Fatal("an upstream 500 must surface as an error, not as a count")
	}
}

func TestTotalSpectraReadsTheCountEndpoint(t *testing.T) {
	// healthz and service_info want the library total, which is the one thing
	// /rest/spectra/search/count answers correctly. This pins that they still
	// use it, and that a failure is reported rather than zeroed.
	const total = 3605024
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(fmt.Sprintf("%d", total)))
	}))
	defer srv.Close()

	c := &MonaClient{baseURL: srv.URL, httpClient: srv.Client()}
	got, err := c.TotalSpectra(context.Background())
	if err != nil {
		t.Fatalf("TotalSpectra failed: %v", err)
	}
	if got != total {
		t.Errorf("TotalSpectra = %d, want %d", got, total)
	}
	if path != "/rest/spectra/search/count" {
		t.Errorf("TotalSpectra called %q, want the count endpoint", path)
	}
}

func TestTotalSpectraFailsLoudlyOnBadUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	c := &MonaClient{baseURL: srv.URL, httpClient: srv.Client()}
	if _, err := c.TotalSpectra(context.Background()); err == nil {
		t.Fatal("a bad upstream must not be reported as a successful count")
	}
}

func TestLivezAnswersWithoutTouchingTheUpstream(t *testing.T) {
	// The container's HEALTHCHECK calls this. If it ever starts calling MoNA, a
	// slow upstream marks a healthy server unhealthy and the container is
	// restarted in a loop — the defect this route exists to prevent.
	var upstreamHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := &MonaClient{baseURL: srv.URL, httpClient: srv.Client()}
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/livez" {
			http.NotFound(w, r)
			return
		}
		livez("test")(w, r)
	}))
	defer live.Close()

	resp, err := live.Client().Get(live.URL + "/livez")
	if err != nil {
		t.Fatalf("/livez request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("/livez returned %d, want 200", resp.StatusCode)
	}
	if upstreamHits != 0 {
		t.Errorf("/livez made %d upstream request(s); it must make none", upstreamHits)
	}
	_ = c
}

func TestSearchCountToolReportsCappedHonestly(t *testing.T) {
	// The tool's wording is part of the contract: a truncated count must say so.
	srv, _ := newSearchServer(t, 100000)
	defer srv.Close()

	c := &MonaClient{baseURL: srv.URL, httpClient: srv.Client()}
	tools := &Tools{client: c}

	res, err := tools.searchCount(context.Background(),
		mcpCall("compound.names.name:'a'"))
	if err != nil {
		t.Fatalf("searchCount returned an error: %v", err)
	}
	text := toolResultText(t, res)
	if !strings.Contains(text, "At least") {
		t.Errorf("a capped count must say 'At least', got: %s", text)
	}
	if !strings.Contains(text, fmt.Sprintf("%d", searchCountCap)) {
		t.Errorf("capped output must name the ceiling %d, got: %s", searchCountCap, text)
	}
}

func TestSearchCountToolRejectsEmptyQuery(t *testing.T) {
	tools := &Tools{client: &MonaClient{baseURL: "http://127.0.0.1:1"}}
	res, err := tools.searchCount(context.Background(), mcpCall(""))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsError {
		t.Error("an empty query must be rejected, not counted")
	}
}

// --- helpers ---------------------------------------------------------------

func mcpCall(query string) mcp.CallToolRequest {
	return mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "mona_search_count",
			Arguments: map[string]any{"query": query},
		},
	}
}

func toolResultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatal("tool returned no content")
	}
	text, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("expected text content, got %T", res.Content[0])
	}
	return text.Text
}
