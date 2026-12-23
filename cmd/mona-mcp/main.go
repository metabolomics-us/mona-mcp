package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const (
	monaBaseURL = "https://mona.fiehnlab.ucdavis.edu"

	// searchCountPages is the ceiling on the pagination walk behind
	// mona_search_count. See SearchCount for why the amplification is bounded:
	// one public MCP call must not fan out into many upstream requests, because
	// the rate limiter counts one request per token and cannot see the fan-out.
	searchCountPages = 10
	// countWalkBudget is the wall-clock bound on that walk, so a slow upstream
	// cannot hold a server goroutine indefinitely.
	countWalkBudget = 25 * time.Second

	// upstreamTimeout bounds every single MoNA request. Some queries are
	// pathologically slow upstream (unindexed InChIKey or metaData.value
	// filters ran past 30-60 s on 2026-12-09); they must fail in bounded time
	// with an actionable message instead of holding a caller and a goroutine.
	upstreamTimeout = 20 * time.Second

	// Response cache bounds; see respCache.
	cacheTTL        = 5 * time.Minute
	cacheMaxEntries = 1000
	cacheMaxBytes   = 64 << 20
)

// searchCountCap is what a capped SearchCount can promise: pages x page size.
const searchCountCap = searchCountPages * 100

// Rate limiting per IP
type rateLimiter struct {
	mu       sync.Mutex
	visitors map[string]*visitor
	rate     int           // tokens per refill period
	burst    int           // max tokens
	refill   time.Duration // refill period
}

type visitor struct {
	tokens   int
	lastSeen time.Time
}

func newRateLimiter(rate, burst int, refill time.Duration) *rateLimiter {
	rl := &rateLimiter{
		visitors: make(map[string]*visitor),
		rate:     rate,
		burst:    burst,
		refill:   refill,
	}
	go rl.cleanup()
	return rl
}

func (rl *rateLimiter) cleanup() {
	for {
		time.Sleep(rl.refill * 2)
		rl.mu.Lock()
		for ip, v := range rl.visitors {
			if time.Since(v.lastSeen) > rl.refill*3 {
				delete(rl.visitors, ip)
			}
		}
		rl.mu.Unlock()
	}
}

func (rl *rateLimiter) allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	v, exists := rl.visitors[ip]
	now := time.Now()

	if !exists {
		rl.visitors[ip] = &visitor{tokens: rl.burst - 1, lastSeen: now}
		return true
	}

	// Refill tokens based on time elapsed
	elapsed := now.Sub(v.lastSeen)
	refillTokens := int(elapsed / rl.refill)
	if refillTokens > 0 {
		v.tokens = min(v.tokens+refillTokens*rl.rate, rl.burst)
		v.lastSeen = now
	}

	if v.tokens > 0 {
		v.tokens--
		return true
	}

	return false
}

func (rl *rateLimiter) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		if !rl.allow(ip) {
			http.Error(w, "Rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// clientIP identifies the caller for rate limiting.
//
// X-Forwarded-For is attacker-controlled, so which entry of the chain is trusted
// decides whether this limiter works at all. The vhost appends with
// $proxy_add_x_forwarded_for, which means the final entry is the address nginx
// actually observed on the socket; every entry before it is whatever the client
// chose to send.
//
// Taking the leftmost entry handed the decision to the client. Measured on the
// live host with 30 requests: a run where every request carried a different
// forged X-Forwarded-For was throttled far less than a run under a single
// forged address, because each forged value minted a fresh token bucket. The
// application limiter was bypassed entirely; only nginx's per-real-IP limit
// remained. That is the bug fixed here.
//
// With the vhost as the only ingress, the last entry is always the real peer,
// so reading it is strictly better than reading the first. If the service is
// ever exposed directly, RemoteAddr is used instead — a direct connection has no
// header to forge, and trusting one there would reintroduce the same hole.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		// Trust the rightmost entry: the one this server's own upstream proxy
		// appended, rather than any the client supplied.
		parts := strings.Split(xff, ",")
		if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
			return last
		}
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers",
			"Accept, Content-Type, Mcp-Session-Id, MCP-Protocol-Version, Last-Event-ID")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, MCP-Protocol-Version")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		rpcMethod := ""
		if r.Method == http.MethodPost && r.Body != nil {
			const sniffLimit = 1 << 16
			prefix := make([]byte, sniffLimit)
			n, err := io.ReadFull(r.Body, prefix)
			prefix = prefix[:max(n, 0)]
			if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
				rpcMethod = "<unreadable>"
			} else {
				rpcMethod = sniffRPCMethod(prefix)
			}
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(prefix), r.Body))
		}

		next.ServeHTTP(rec, r)
		log.Printf("mcp: client=%s method=%s rpc=%s status=%d duration=%s",
			clientIP(r), r.Method, rpcMethod, rec.status, time.Since(start).Round(time.Millisecond))
	})
}

func sniffRPCMethod(body []byte) string {
	text := string(body)
	_, rest, _ := strings.Cut(text, `"method"`)
	if rest == "" {
		return ""
	}
	_, rest, _ = strings.Cut(rest, ":")
	rest = strings.TrimSpace(rest)
	if !strings.HasPrefix(rest, `"`) {
		return ""
	}
	end := strings.Index(rest[1:], `"`)
	if end < 0 {
		return ""
	}
	return rest[1 : 1+end]
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

type MonaClient struct {
	baseURL    string
	httpClient *http.Client
	// cache is optional: nil disables caching and request coalescing.
	cache *respCache
	// timeout bounds each upstream request; zero means upstreamTimeout.
	timeout time.Duration
}

func NewMonaClient() *MonaClient {
	return &MonaClient{
		baseURL: monaBaseURL,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		cache: newRespCache(cacheTTL, cacheMaxEntries, cacheMaxBytes),
	}
}

// upstreamError is a non-200 answer from MoNA. It is never cached.
type upstreamError struct {
	status int
	body   string
}

func (e *upstreamError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.status, e.body) }

func (c *MonaClient) requestTimeout() time.Duration {
	if c.timeout > 0 {
		return c.timeout
	}
	return upstreamTimeout
}

// fetchOnce performs one upstream GET. A non-200 answer is an *upstreamError.
func (c *MonaClient) fetchOnce(ctx context.Context, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	const maxBody = 64 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &upstreamError{status: resp.StatusCode, body: string(body)}
	}
	return body, nil
}

// getBody returns the 200 response body for endpoint, from the cache when it
// holds a fresh copy, with identical concurrent requests coalesced. Every
// upstream request is bounded by the per-request timeout; the error for a
// timeout says what to do about it.
func (c *MonaClient) getBody(ctx context.Context, endpoint string) ([]byte, error) {
	timeout := c.requestTimeout()
	var (
		body []byte
		err  error
	)
	if c.cache != nil {
		body, err = c.cache.do(ctx, endpoint, timeout, func(fctx context.Context) ([]byte, error) {
			return c.fetchOnce(fctx, endpoint)
		})
	} else {
		fctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		body, err = c.fetchOnce(fctx, endpoint)
	}
	if err == nil {
		return body, nil
	}
	var ue *upstreamError
	if errors.As(err, &ue) {
		return nil, err
	}
	if ctx.Err() != nil {
		// The caller went away; that is not an upstream problem.
		return nil, fmt.Errorf("request failed: %w", err)
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return nil, &timeoutError{after: timeout}
	}
	return nil, fmt.Errorf("request failed: %w", err)
}

// timeoutError is a MoNA request that exceeded the per-request bound.
type timeoutError struct{ after time.Duration }

func (e *timeoutError) Error() string {
	return fmt.Sprintf("MoNA did not answer within %s. The query is probably too expensive for the upstream "+
		"database (unindexed InChIKey or metaData.value filters are the usual cause). Try a compound-name "+
		"search (compound.names.name:'caffeine'), a SPLASH search (splash.splash:'splash10-...'), or a more "+
		"specific filter", e.after.Round(time.Second))
}

func (c *MonaClient) getJSON(ctx context.Context, endpoint string, out interface{}) error {
	body, err := c.getBody(ctx, endpoint)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode failed: %w", err)
	}
	return nil
}

type Spectrum struct {
	ID          string     `json:"id"`
	Compound    []Compound `json:"compound"`
	Spectrum    string     `json:"spectrum"`
	MetaData    []MetaData `json:"metaData"`
	Annotations []MetaData `json:"annotations"`
	Submitter   *Submitter `json:"submitter,omitempty"`
	Library     *Library   `json:"library,omitempty"`
	Tags        []Tag      `json:"tags,omitempty"`
	Score       *Score     `json:"score,omitempty"`
	Splash      *Splash    `json:"splash,omitempty"`
}

type Compound struct {
	Inchi    string     `json:"inchi,omitempty"`
	InchiKey string     `json:"inchiKey,omitempty"`
	Names    []Name     `json:"names,omitempty"`
	ModFile  string     `json:"molFile,omitempty"`
	MetaData []MetaData `json:"metaData,omitempty"`
	Tags     []Tag      `json:"tags,omitempty"`
}

type Name struct {
	Name     string `json:"name"`
	Computed bool   `json:"computed"`
}

type MetaData struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Unit     string `json:"unit,omitempty"`
	Computed bool   `json:"computed"`
}

type Submitter struct {
	Name string `json:"name"`
}

type Library struct {
	Name string `json:"name"`
}

type Tag struct {
	Name string `json:"name"`
}

type Score struct {
	Total float64 `json:"total"`
}

type Splash struct {
	ID string `json:"id"`
}

// isPlainText reports whether a query is free text rather than a Spring-filter
// expression. MoNA's /rest/spectra/search only accepts filter syntax (field:value,
// quotes, parentheses, comparison operators); handed bare text such as "caffeine"
// or an InChIKey it answers 500/400. Free text is what /rest/spectra/keyword is
// for, so such queries are routed there instead of failing.
func isPlainText(q string) bool {
	return strings.TrimSpace(q) != "" && !strings.ContainsAny(q, ":'\"()<>=~!")
}

func (c *MonaClient) SearchSpectra(ctx context.Context, query string, page, size int) ([]Spectrum, error) {
	// WHY KEYWORD ONLY FOR PLAIN TEXT: /rest/spectra/keyword is a partial,
	// fuzzy match over names and InChIKey ("caffeine" returns more spectra than
	// the exact compound.names.name:'caffeine' filter, and it has no count
	// endpoint). Swapping it in for a field-qualified filter would change which
	// spectra come back, so it is used only where the filter endpoint has no
	// valid answer at all.
	route := "search"
	if isPlainText(query) {
		route = "keyword"
	}
	endpoint := fmt.Sprintf("%s/rest/spectra/%s?query=%s&page=%d&size=%d", c.baseURL, route, url.QueryEscape(query), page, size)

	var spectra []Spectrum
	if err := c.getJSON(ctx, endpoint, &spectra); err != nil {
		return nil, err
	}
	return spectra, nil
}

func (c *MonaClient) GetSpectrum(ctx context.Context, id string) (*Spectrum, error) {
	endpoint := fmt.Sprintf("%s/rest/spectra/%s", c.baseURL, url.PathEscape(id))

	var spectrum Spectrum
	if err := c.getJSON(ctx, endpoint, &spectrum); err != nil {
		var ue *upstreamError
		if errors.As(err, &ue) && ue.status == http.StatusNotFound {
			return nil, fmt.Errorf("spectrum %s not found", id)
		}
		return nil, err
	}
	return &spectrum, nil
}

// SearchCount reports how many spectra match a query.
//
// The primary path is ONE request to /rest/spectra/search/count?query=..., which
// honours the filter (verified 2026-12-09: compound.names.name:'caffeine' -> 6,
// 'glucose' -> 11, a nonsense name -> 0, each equal to the result count of
// /rest/spectra/search) and answers in about a second. The count is exact, so
// the returned capped flag is false.
//
// An older version of this code walked /rest/spectra/search page by page because
// the count endpoint then ignored the filter and returned the whole-library
// total. That is no longer true, but the walk is kept as a FALLBACK for when the
// count call fails (older or misbehaving upstream, non-200, undecodable body).
// It is not used when the count call timed out: the same query would almost
// certainly stall the walk's first page too, and the caller would wait twice.
//
// # WHY THE FALLBACK WALK IS CAPPED
//
// The walk fetches pages of 100 until a short page arrives, so its result is
// the number of matches up to the cap, and the capped flag says when the true
// total may be higher. It is capped at searchCountPages because the per-client
// rate limiter and nginx's limit_req each count ONE MCP request per token, so
// neither sees fan-out: an uncapped walk would let one unauthenticated call
// drive many sequential upstream requests and pin a goroutine for all of them.
// 10 pages x 100 bounds the worst case at 10 requests, and countWalkBudget
// bounds it in wall-clock time. The count endpoint path has no such
// amplification: it is a single request.
func (c *MonaClient) SearchCount(ctx context.Context, query string) (int64, bool, error) {
	// Free text has no count endpoint (it is not a filter, so /search/count
	// answers 500); count it by walking the keyword results, capped as below.
	if isPlainText(query) {
		return c.searchCountWalk(ctx, query)
	}
	endpoint := fmt.Sprintf("%s/rest/spectra/search/count?query=%s", c.baseURL, url.QueryEscape(query))
	var n int64
	err := c.getJSON(ctx, endpoint, &n)
	if err == nil {
		return n, false, nil
	}
	var te *timeoutError
	if errors.As(err, &te) || ctx.Err() != nil {
		return 0, false, err
	}
	return c.searchCountWalk(ctx, query)
}

func (c *MonaClient) searchCountWalk(ctx context.Context, query string) (int64, bool, error) {
	const (
		pageSize = 100 // the API's accepted maximum for /rest/spectra/search
		maxPages = searchCountPages
	)

	// One caller must not be able to hold a goroutine hostage by making the
	// walk drag on; the request context alone is not a deadline here.
	walkCtx, cancel := context.WithTimeout(ctx, countWalkBudget)
	defer cancel()

	total := int64(0)
	for page := 0; page < maxPages; page++ {
		if walkCtx.Err() != nil {
			return total, true, walkCtx.Err()
		}

		batch, err := c.SearchSpectra(walkCtx, query, page, pageSize)
		if err != nil {
			return 0, false, err
		}

		total += int64(len(batch))

		// A short page is the last one. Reaching maxPages exactly is the only
		// ambiguous case, and it is reported as capped rather than guessed at.
		if len(batch) < pageSize {
			return total, false, nil
		}
	}

	return total, true, nil
}

func (c *MonaClient) ListSpectra(ctx context.Context, page, size int) ([]Spectrum, error) {
	endpoint := fmt.Sprintf("%s/rest/spectra?page=%d&size=%d", c.baseURL, page, size)

	var spectra []Spectrum
	if err := c.getJSON(ctx, endpoint, &spectra); err != nil {
		return nil, err
	}
	return spectra, nil
}

func filterSpectrumFields(s Spectrum, includeFullSpectrum bool) map[string]interface{} {
	result := map[string]interface{}{
		"id": s.ID,
	}

	if len(s.Compound) > 0 {
		compounds := make([]map[string]interface{}, 0, len(s.Compound))
		for _, c := range s.Compound {
			compound := map[string]interface{}{
				"inchiKey": c.InchiKey,
			}
			if len(c.Names) > 0 {
				names := make([]string, 0, len(c.Names))
				for _, n := range c.Names {
					names = append(names, n.Name)
				}
				compound["names"] = names
			}
			if c.Inchi != "" {
				compound["inchi"] = c.Inchi
			}
			if !includeFullSpectrum && c.ModFile != "" {
				compound["molFile"] = "[omitted - use include_full_data=true]"
			} else if c.ModFile != "" {
				compound["molFile"] = c.ModFile
			}
			compounds = append(compounds, compound)
		}
		result["compound"] = compounds
	}

	if includeFullSpectrum && s.Spectrum != "" {
		result["spectrum"] = s.Spectrum
	} else if s.Spectrum != "" {
		lines := strings.Split(s.Spectrum, "\n")
		result["spectrum_summary"] = fmt.Sprintf("%d peaks (full data available with include_full_data=true)", len(lines))
	}

	if len(s.MetaData) > 0 {
		metadata := make([]map[string]string, 0, len(s.MetaData))
		for _, m := range s.MetaData {
			metadata = append(metadata, map[string]string{
				"name":  m.Name,
				"value": m.Value,
			})
		}
		result["metadata"] = metadata
	}

	if s.Submitter != nil {
		result["submitter"] = s.Submitter.Name
	}
	if s.Library != nil {
		result["library"] = s.Library.Name
	}

	return result
}

type Tools struct {
	client *MonaClient
	totals *totalCache // nil: always ask MoNA
}

func (t *Tools) searchSpectra(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()
	plan, err := planSearch(paramsFromArgs(args))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	query := plan.Query

	page := 0
	if p, ok := args["page"].(float64); ok {
		page = int(p)
	}

	size := 10
	if s, ok := args["size"].(float64); ok {
		size = int(s)
		if size > 100 {
			size = 100
		}
	}

	includeFull := false
	if f, ok := args["include_full_data"].(bool); ok {
		includeFull = f
	}

	spectra, err := t.client.SearchSpectra(ctx, query, page, size)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("search failed: %v", err)), nil
	}

	results := make([]map[string]interface{}, 0, len(spectra))
	for _, spec := range spectra {
		results = append(results, filterSpectrumFields(spec, includeFull))
	}

	jsonBytes, _ := json.MarshalIndent(results, "", "  ")
	return mcp.NewToolResultText(string(jsonBytes)), nil
}

func (t *Tools) getSpectrum(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()
	id, _ := args["id"].(string)
	if id == "" {
		return mcp.NewToolResultError("id is required"), nil
	}

	includeFull := false
	if f, ok := args["include_full_data"].(bool); ok {
		includeFull = f
	}

	spectrum, err := t.client.GetSpectrum(ctx, id)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("get failed: %v", err)), nil
	}

	result := filterSpectrumFields(*spectrum, includeFull)
	jsonBytes, _ := json.MarshalIndent(result, "", "  ")
	return mcp.NewToolResultText(string(jsonBytes)), nil
}

func (t *Tools) searchCount(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()
	plan, err := planSearch(paramsFromArgs(args))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	query := plan.Query

	count, capped, err := t.client.SearchCount(ctx, query)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("count failed: %v", err)), nil
	}

	// Say so when the answer may be low. Reporting a truncated count as exact
	// would be the same class of lie as the old endpoint's unfiltered total.
	if capped {
		return mcp.NewToolResultText(fmt.Sprintf(
			"At least %d results (capped at %d; narrow the query for an exact count)",
			count, searchCountCap)), nil
	}

	return mcp.NewToolResultText(fmt.Sprintf("Total results: %d", count)), nil
}

func (t *Tools) listSpectra(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()

	page := 0
	if p, ok := args["page"].(float64); ok {
		page = int(p)
	}

	size := 10
	if s, ok := args["size"].(float64); ok {
		size = int(s)
		if size > 100 {
			size = 100
		}
	}

	includeFull := false
	if f, ok := args["include_full_data"].(bool); ok {
		includeFull = f
	}

	spectra, err := t.client.ListSpectra(ctx, page, size)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("list failed: %v", err)), nil
	}

	results := make([]map[string]interface{}, 0, len(spectra))
	for _, spec := range spectra {
		results = append(results, filterSpectrumFields(spec, includeFull))
	}

	jsonBytes, _ := json.MarshalIndent(results, "", "  ")
	return mcp.NewToolResultText(string(jsonBytes)), nil
}

// TotalSpectra reports the size of the whole library.
//
// With an empty query /rest/spectra/search/count returns the whole-library
// total. It deliberately bypasses the response cache: the healthz refresher must
// observe the upstream's real state each time, not a cached success.
func (c *MonaClient) TotalSpectra(ctx context.Context) (int64, error) {
	endpoint := fmt.Sprintf("%s/rest/spectra/search/count?query=", c.baseURL)

	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return 0, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	var count int64
	if err := json.NewDecoder(resp.Body).Decode(&count); err != nil {
		return 0, fmt.Errorf("decode failed: %w", err)
	}

	return count, nil
}

// total is the library size: the one /healthz keeps fresh, or, while that is
// not healthy, a direct answer from MoNA (2-7 s).
func (t *Tools) total(ctx context.Context) (int64, error) {
	if t.totals != nil {
		if snap := t.totals.snapshot(); snap.healthy(time.Now(), t.totals.maxAge) {
			return snap.Count, nil
		}
	}
	return t.client.TotalSpectra(ctx)
}

func (t *Tools) serviceInfo(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	count, err := t.total(ctx)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("status check failed: %v", err)), nil
	}

	info := map[string]interface{}{
		"service":       "mona-mcp",
		"version":       "1.0.0",
		"base_url":      monaBaseURL,
		"total_spectra": count,
		"status":        "operational",
	}

	jsonBytes, _ := json.MarshalIndent(info, "", "  ")
	return mcp.NewToolResultText(string(jsonBytes)), nil
}

// livez reports whether THIS PROCESS is serving, and nothing else.
//
// This is deliberately not /healthz. healthz asks the MoNA upstream how many
// spectra it holds and answers 503 when that fails — correct for a status
// endpoint a human reads, fatal for a Docker HEALTHCHECK, which decides whether
// to restart the container. The two questions must not share a route:
//
//   - healthz makes an upstream call with a 30s client timeout before it writes
//     any byte, so a slow upstream means no response at all within Docker's
//     3s probe timeout. Accepting a 503 status does not help, because a slow
//     upstream never sends one.
//   - The upstream count query measured 2.99s against that 2s window on
//     2026-12-09, so a perfectly healthy mona-mcp was marked unhealthy.
//
// Restarting this container cannot repair mona.fiehnlab.ucdavis.edu, and doing
// it in a loop only takes the portal probe down with it. So livez touches no
// network at all: it writes a fixed body and returns. Any HTTP response from
// this route proves the process is listening and serving.
func livez(version string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "ok",
			"version": version,
		})
	}
}

func healthz(cache *totalCache, version string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		snap := cache.snapshot()
		w.Header().Set("Content-Type", "application/json")
		body := map[string]interface{}{
			"version":  version,
			"base_url": monaBaseURL,
		}
		if !snap.OKAt.IsZero() {
			body["total_spectra"] = snap.Count
			body["checked_at"] = snap.OKAt.UTC().Format(time.RFC3339)
		}
		if snap.healthy(time.Now(), cache.maxAge) {
			body["status"] = "ok"
			json.NewEncoder(w).Encode(body)
			return
		}
		body["status"] = "degraded"
		switch {
		case snap.Err != nil:
			body["error"] = snap.Err.Error()
		case !snap.Attempted:
			body["error"] = "upstream not checked yet"
		default:
			body["error"] = "last successful upstream check is stale"
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(body)
	}
}

// newServer registers every tool. All of them only read the public MoNA API,
// so each is annotated read-only, non-destructive and idempotent: without the
// annotations mcp-go reports readOnlyHint=false/destructiveHint=true, and
// clients that honour them ask for confirmation before every search.
func newServer(tools *Tools, version string) *mcpserver.MCPServer {
	s := mcpserver.NewMCPServer(
		"mona-mcp",
		version,
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithInstructions("MoNA MCP provides read-only access to the MassBank of North America spectral library (~3.6M spectra). Search with mona_search_spectra / mona_search_count using the structured parameters (name, inchikey, splash, cas, formula, id, library, tag, ion_mode, ms_level): the server builds the correct, indexed query for the current MoNA API. Do not write old MoNA syntax (==, =q=, =match=, exists()); raw queries are validated and rejected with the correct form. Use mona_get_spectrum for full spectrum data by ID and mona_service_info for database statistics."),
	)

	s.AddTool(mcp.NewTool("mona_search_spectra",
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDescription("Search MoNA spectra. Give structured parameters (name, inchikey, splash, cas, formula, id, library, tag, ion_mode, ms_level; combined with AND) and mona-mcp builds a correct, indexed query for MoNA's current API; or give an advanced query. Invalid or old-syntax queries are rejected with the correct form instead of being sent. Upstream calls time out after 20 s."),
		mcp.WithString("query", mcp.Description("Advanced: a Spring-filter expression or plain text. "+queryHelp)),
		mcp.WithString("name", mcp.Description("Exact compound name; tried as given, lower-case, Capitalised and UPPER-case (MoNA names are case-sensitive)")),
		mcp.WithString("name_contains", mcp.Description("Substring of a compound name (pattern match, ~3 s)")),
		mcp.WithString("inchikey", mcp.Description("Full InChIKey, e.g. RYYVLZVUVIJVGH-UHFFFAOYSA-N")),
		mcp.WithString("splash", mcp.Description("Full SPLASH, e.g. splash10-01p9-0900000000-c13f5d64017762ce8009")),
		mcp.WithString("cas", mcp.Description("CAS number, e.g. 58-08-2 (not combinable with formula)")),
		mcp.WithString("formula", mcp.Description("Molecular formula, e.g. C8H10N4O2 (not combinable with cas)")),
		mcp.WithString("id", mcp.Description("MoNA spectrum id")),
		mcp.WithString("library", mcp.Description("Library name, e.g. MassBank")),
		mcp.WithString("tag", mcp.Description("Spectrum tag, e.g. LC-MS, GC-MS")),
		mcp.WithString("ion_mode", mcp.Description("positive or negative (not combinable with ms_level)")),
		mcp.WithString("ms_level", mcp.Description("MS1, MS2, ... (not combinable with ion_mode)")),
		mcp.WithNumber("page", mcp.Description("Page number (0-indexed, default: 0)")),
		mcp.WithNumber("size", mcp.Description("Page size (default: 10, max: 100)")),
		mcp.WithBoolean("include_full_data", mcp.Description("Include full spectrum text and molFile (default: false)")),
	), tools.searchSpectra)

	s.AddTool(mcp.NewTool("mona_get_spectrum",
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDescription("Get full spectrum details by MoNA ID"),
		mcp.WithString("id", mcp.Required(), mcp.Description("MoNA spectrum ID (e.g., MoNA_0000001)")),
		mcp.WithBoolean("include_full_data", mcp.Description("Include full spectrum text and molFile (default: false)")),
	), tools.getSpectrum)

	s.AddTool(mcp.NewTool("mona_search_count",
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDescription("Count spectra exactly, with the same parameters as mona_search_spectra (one upstream request). Plain-text keyword queries are counted by walking results, capped at 1000."),
		mcp.WithString("query", mcp.Description("Advanced: a Spring-filter expression or plain text. "+queryHelp)),
		mcp.WithString("name", mcp.Description("Exact compound name; tried as given, lower-case, Capitalised and UPPER-case (MoNA names are case-sensitive)")),
		mcp.WithString("name_contains", mcp.Description("Substring of a compound name (pattern match, ~3 s)")),
		mcp.WithString("inchikey", mcp.Description("Full InChIKey, e.g. RYYVLZVUVIJVGH-UHFFFAOYSA-N")),
		mcp.WithString("splash", mcp.Description("Full SPLASH, e.g. splash10-01p9-0900000000-c13f5d64017762ce8009")),
		mcp.WithString("cas", mcp.Description("CAS number, e.g. 58-08-2 (not combinable with formula)")),
		mcp.WithString("formula", mcp.Description("Molecular formula, e.g. C8H10N4O2 (not combinable with cas)")),
		mcp.WithString("id", mcp.Description("MoNA spectrum id")),
		mcp.WithString("library", mcp.Description("Library name, e.g. MassBank")),
		mcp.WithString("tag", mcp.Description("Spectrum tag, e.g. LC-MS, GC-MS")),
		mcp.WithString("ion_mode", mcp.Description("positive or negative (not combinable with ms_level)")),
		mcp.WithString("ms_level", mcp.Description("MS1, MS2, ... (not combinable with ion_mode)")),
	), tools.searchCount)

	s.AddTool(mcp.NewTool("mona_list_spectra",
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDescription("List all spectra with pagination"),
		mcp.WithNumber("page", mcp.Description("Page number (0-indexed, default: 0)")),
		mcp.WithNumber("size", mcp.Description("Page size (default: 10, max: 100)")),
		mcp.WithBoolean("include_full_data", mcp.Description("Include full spectrum text and molFile (default: false)")),
	), tools.listSpectra)

	s.AddTool(mcp.NewTool("mona_service_info",
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDescription("Get MoNA service status and database statistics"),
	), tools.serviceInfo)

	return s
}

func main() {
	client := NewMonaClient()
	totals := newTotalCache(client.TotalSpectra, 5*time.Minute)
	tools := &Tools{client: client, totals: totals}

	version := "1.0.0"
	if v := os.Getenv("VERSION"); v != "" {
		version = v
	}

	s := newServer(tools, version)

	// Streamable HTTP transport (stateless, like cts-lite)
	streamable := mcpserver.NewStreamableHTTPServer(s, mcpserver.WithStateLess(true))

	// Rate limiting: 50 req/min = ~0.83 req/sec, burst 20
	rateLimiter := newRateLimiter(1, 20, time.Second)

	// Build handler chain: CORS -> rate limit -> logging -> MCP
	mcpHandler := http.Handler(streamable)
	mcpHandler = logRequests(mcpHandler)
	mcpHandler = rateLimiter.middleware(mcpHandler)
	mcpHandler = corsMiddleware(mcpHandler)

	http.Handle("/mcp", mcpHandler)
	// healthz answers from a background-refreshed library total, never by
	// calling MoNA per request. See totalCache.
	go totals.run(context.Background())
	http.Handle("/healthz", healthz(totals, version))
	// Liveness for the container's HEALTHCHECK: no upstream call, so a slow
	// MoNA API cannot make a healthy server look broken. See livez.
	http.Handle("/livez", livez(version))

	port := ":8080"
	if p := os.Getenv("PORT"); p != "" {
		port = ":" + p
	}

	log.Printf("mona-mcp server starting on port %s", port[1:])
	log.Printf("base URL: %s", monaBaseURL)
	log.Printf("version: %s", version)

	if err := http.ListenAndServe(port, nil); err != nil {
		log.Fatalf("server error: %v", err)
	}
}
