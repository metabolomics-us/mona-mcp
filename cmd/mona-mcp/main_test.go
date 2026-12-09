package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The rate limiter is the one piece of defence that stands between the public
// internet and the MoNA upstream, so its refill arithmetic is tested directly
// rather than assumed. A token bucket that refills too fast or never refills is
// both a bug worth catching: the first makes the limiter pointless, the second
// turns a busy lab into a 429 farm.

func TestRateLimiterAllowsBurstThenRefuses(t *testing.T) {
	// burst 3, rate 1/s: three immediate requests pass, the fourth is refused
	// because no refill period has elapsed.
	rl := newRateLimiter(1, 3, time.Hour)

	for i := 0; i < 3; i++ {
		if !rl.allow("10.0.0.1") {
			t.Fatalf("request %d of burst should be allowed", i+1)
		}
	}
	if rl.allow("10.0.0.1") {
		t.Fatal("4th request should be refused once the burst is exhausted")
	}
}

func TestRateLimiterRefillsOverTime(t *testing.T) {
	// rate 1000/s with a 1ms refill period and burst 1.
	rl := newRateLimiter(1000, 1, time.Millisecond)

	if !rl.allow("10.0.0.2") {
		t.Fatal("first request should be allowed")
	}
	if rl.allow("10.0.0.2") {
		t.Fatal("second request should be refused before any refill")
	}

	time.Sleep(5 * time.Millisecond)

	if !rl.allow("10.0.0.2") {
		t.Fatal("request after a refill period should be allowed")
	}
}

func TestRateLimiterIsPerIP(t *testing.T) {
	// Exhausting one client must not deny another: the bucket is keyed by IP.
	rl := newRateLimiter(1, 1, time.Hour)

	if !rl.allow("10.0.0.3") {
		t.Fatal("first client should be allowed")
	}
	if rl.allow("10.0.0.3") {
		t.Fatal("second request from the same client should be refused")
	}
	if !rl.allow("10.0.0.4") {
		t.Fatal("a different client must have its own bucket")
	}
}

func TestRateLimiterMiddlewareReturns429(t *testing.T) {
	rl := newRateLimiter(1, 1, time.Hour)
	handler := rl.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.RemoteAddr = "10.0.0.5:1234"

	first := httptest.NewRecorder()
	handler.ServeHTTP(first, req)
	if first.Code != http.StatusOK {
		t.Fatalf("first request: want 200, got %d", first.Code)
	}

	second := httptest.NewRecorder()
	handler.ServeHTTP(second, req)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second request: want 429, got %d", second.Code)
	}
}

func TestClientIPPrefersTheEntryNginxAppended(t *testing.T) {
	// The vhost sets X-Forwarded-For with $proxy_add_x_forwarded_for, so the
	// last entry is the peer nginx observed and everything before it is chosen
	// by the client. Keying on the first entry handed the rate limiter to the
	// attacker; see clientIP for the measurement that showed it.
	cases := []struct {
		name   string
		xff    string
		remote string
		want   string
	}{
		{
			name:   "single XFF entry is the observed peer",
			xff:    "203.0.113.9",
			remote: "192.0.2.1:5555",
			want:   "203.0.113.9",
		},
		{
			name:   "last entry of a chain wins, not the client's own claim",
			xff:    "203.0.113.9, 198.51.100.7, 192.0.2.1",
			remote: "192.0.2.1:5555",
			want:   "192.0.2.1",
		},
		{
			name:   "a forged prefix cannot mint a fresh bucket",
			xff:    "1.2.3.4, 5.6.7.8, 9.10.11.12, 203.0.113.9",
			remote: "192.0.2.1:5555",
			want:   "203.0.113.9",
		},
		{
			name:   "X-Real-IP is ignored: a client can set it too",
			xff:    "192.0.2.1",
			remote: "198.51.100.7:4321",
			want:   "192.0.2.1",
		},
		{
			name:   "RemoteAddr without a port is used as-is",
			remote: "192.0.2.1",
			want:   "192.0.2.1",
		},
		{
			name:   "RemoteAddr port is stripped",
			remote: "192.0.2.1:43210",
			want:   "192.0.2.1",
		},
		{
			name:   "no headers means RemoteAddr",
			remote: "203.0.113.50:1234",
			want:   "203.0.113.50",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			req.RemoteAddr = tc.remote
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			got := clientIP(req)
			if got != tc.want {
				t.Fatalf("clientIP() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRotatingForgedXFFCannotEvadeTheLimiter is the end-to-end form of the
// security finding: the whole point is that a caller cannot escape their bucket
// by varying a header. Before the fix, each distinct forged value minted a new
// bucket and the limiter never fired.
func TestRotatingForgedXFFCannotEvadeTheLimiter(t *testing.T) {
	var hits int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	})
	// A bucket that only ever allows one request, so any second pass-through
	// means the limiter was sidestepped. The refill period is an hour, so nothing
	// tops the bucket up during the test.
	rl := newRateLimiter(1, 1, time.Hour)
	srv := httptest.NewServer(rl.middleware(h))
	defer srv.Close()

	// Real HTTP over loopback, so RemoteAddr is genuinely 127.0.0.1 on every
	// request and the only spoofable input is the header.
	//
	// The vhost now sets X-Forwarded-For to $remote_addr, so a single-entry value
	// IS the observed peer and is trusted. What must not happen is a client
	// value surviving alongside it: with the chain form, the entry nginx
	// appended is last, and that is the one clientIP reads.
	client := &http.Client{}
	for i := 0; i < 20; i++ {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		// Mimic the fixed vhost: the real peer, appended after whatever the
		// client claimed. The client claims a different address on every request.
		req.Header.Set("X-Forwarded-For",
			fmt.Sprintf("198.51.100.%d, 127.0.0.1", i))

		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()

		if i == 0 {
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("first request got %d, want 200", resp.StatusCode)
			}
			continue
		}
		if hits != 1 {
			t.Fatalf("request %d passed through the limiter despite rotating a forged "+
				"X-Forwarded-For; hits=%d", i, hits)
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("request %d got %d, want 429", i, resp.StatusCode)
		}
	}
}

func TestSniffRPCMethod(t *testing.T) {
	// sniffRPCMethod exists so the request log can name the method without
	// parsing the body twice. A wrong answer here mislabels telemetry, so the
	// shapes that actually arrive over the wire are pinned.
	cases := []struct {
		name string
		body string
		want string
	}{
		{"tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "tools/list"},
		{"tools/call", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mona_get_spectrum"}}`, "tools/call"},
		{"initialize", `{"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, "initialize"},
		{"method with spaces around colon", `{"method" : "ping"}`, "ping"},
		{"no method key", `{"jsonrpc":"2.0","id":1,"params":{}}`, ""},
		{"method not a string", `{"method":42}`, ""},
		{"unterminated string", `{"method":"tools/list`, ""},
		{"empty body", ``, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sniffRPCMethod([]byte(tc.body)); got != tc.want {
				t.Fatalf("sniffRPCMethod(%q) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

func TestFilterSpectrumFieldsOmitsHeavyByDefault(t *testing.T) {
	// The default response must not carry the full spectrum text or molFile:
	// those are the heavy fields that made the first version of this tool
	// return megabytes for a single search hit.
	s := Spectrum{
		ID:       "MoNA_0000001",
		Spectrum: "100.0 1.0\n200.0 2.0\n300.0 3.0",
		Compound: []Compound{{
			InchiKey: "UYOHWXHDCDNLHC-UHFFFAOYSA-N",
			ModFile:  "\n     Express\n\n  1  2\n",
			Names:    []Name{{Name: "caffeine"}},
		}},
	}

	got := filterSpectrumFields(s, false)

	if got["id"] != "MoNA_0000001" {
		t.Errorf("id = %v, want MoNA_0000001", got["id"])
	}
	if _, ok := got["spectrum"]; ok {
		t.Error("spectrum must be omitted when include_full_data is false")
	}
	summary, ok := got["spectrum_summary"].(string)
	if !ok {
		t.Fatalf("spectrum_summary missing or not a string: %v", got["spectrum_summary"])
	}
	if !strings.Contains(summary, "3 peaks") {
		t.Errorf("spectrum_summary = %q, want it to mention 3 peaks", summary)
	}

	compounds, ok := got["compound"].([]map[string]interface{})
	if !ok || len(compounds) != 1 {
		t.Fatalf("compound = %#v, want one entry", got["compound"])
	}
	if molFile, ok := compounds[0]["molFile"].(string); !ok || !strings.HasPrefix(molFile, "[omitted") {
		t.Errorf("molFile = %v, want an omission marker", compounds[0]["molFile"])
	}
}

func TestFilterSpectrumFieldsIncludesFullDataWhenAsked(t *testing.T) {
	s := Spectrum{
		ID:       "MoNA_0000002",
		Spectrum: "100.0 1.0\n200.0 2.0",
		Compound: []Compound{{
			InchiKey: "UYOHWXHDCDNLHC-UHFFFAOYSA-N",
			ModFile:  "real molfile body",
		}},
	}

	got := filterSpectrumFields(s, true)

	if got["spectrum"] != s.Spectrum {
		t.Errorf("spectrum = %v, want the full text", got["spectrum"])
	}
	if _, ok := got["spectrum_summary"]; ok {
		t.Error("spectrum_summary must not accompany the full spectrum")
	}
	compounds := got["compound"].([]map[string]interface{})
	if compounds[0]["molFile"] != "real molfile body" {
		t.Errorf("molFile = %v, want the real body", compounds[0]["molFile"])
	}
}

func TestFilterSpectrumFieldsCarriesMetadataAndProvenance(t *testing.T) {
	submitter := &Submitter{Name: "RIKEN NMSRC"}
	library := &Library{Name: "GC-MS"}
	s := Spectrum{
		ID: "MoNA_0000003",
		Compound: []Compound{{
			InchiKey: "AAA",
			Names:    []Name{{Name: "aspirin"}, {Name: "2-acetoxybenzoic acid"}},
			Inchi:    "InChI=1S/C9H8O4",
		}},
		MetaData:  []MetaData{{Name: "retention_time", Value: "12.34"}, {Name: "collision_energy", Value: "20"}},
		Submitter: submitter,
		Library:   library,
	}

	got := filterSpectrumFields(s, false)

	if got["submitter"] != "RIKEN NMSRC" {
		t.Errorf("submitter = %v", got["submitter"])
	}
	if got["library"] != "GC-MS" {
		t.Errorf("library = %v", got["library"])
	}
	meta, ok := got["metadata"].([]map[string]string)
	if !ok || len(meta) != 2 {
		t.Fatalf("metadata = %#v, want two entries", got["metadata"])
	}
	if meta[0]["name"] != "retention_time" || meta[0]["value"] != "12.34" {
		t.Errorf("metadata[0] = %v", meta[0])
	}

	compounds := got["compound"].([]map[string]interface{})
	names, ok := compounds[0]["names"].([]string)
	if !ok || len(names) != 2 || names[1] != "2-acetoxybenzoic acid" {
		t.Errorf("names = %#v, want both aliases in order", compounds[0]["names"])
	}
	if compounds[0]["inchi"] != "InChI=1S/C9H8O4" {
		t.Errorf("inchi = %v", compounds[0]["inchi"])
	}
}

func TestStatusRecorderCapturesCode(t *testing.T) {
	inner := httptest.NewRecorder()
	rec := &statusRecorder{ResponseWriter: inner}

	rec.WriteHeader(http.StatusTeapot)
	if rec.status != http.StatusTeapot {
		t.Fatalf("status = %d, want %d", rec.status, http.StatusTeapot)
	}
	if inner.Code != http.StatusTeapot {
		t.Fatalf("downstream writer did not see the code: %d", inner.Code)
	}
}

func TestCORSMiddlewareAnswersPreflight(t *testing.T) {
	called := false
	handler := corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	options := httptest.NewRecorder()
	handler.ServeHTTP(options, httptest.NewRequest(http.MethodOptions, "/mcp", nil))
	if options.Code != http.StatusOK {
		t.Fatalf("OPTIONS: want 200, got %d", options.Code)
	}
	if called {
		t.Error("OPTIONS must short-circuit and not reach the handler")
	}
	if options.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("Allow-Origin = %q", options.Header().Get("Access-Control-Allow-Origin"))
	}

	post := httptest.NewRecorder()
	handler.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if !called {
		t.Error("POST must reach the handler")
	}
}
